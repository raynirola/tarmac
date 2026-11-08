# Acme Payments: a test-mode card checkout for invoices. It looks invoices up in the
# invoices app over the private network, checks a test card, and publishes the payment
# to RabbitMQ for billing-mailer to record. It never stores or logs a full card number:
# only the brand and the last four digits leave the request.

require "amqp-client"
require "erb"
require "json"
require "logger"
require "net/http"
require "securerandom"
require "time"
require "uri"
require "date"
require "fileutils"

module Payments
  INVOICES_URL = ENV.fetch("INVOICES_URL", "").strip.chomp("/")
  AMQP_URL = ENV.fetch("AMQP_URL", "").strip
  QUEUE = ENV.fetch("PAYMENTS_QUEUE", "").strip.then { |q| q.empty? ? "payments" : q }
  STRIPE_KEY = ENV.fetch("STRIPE_SECRET_KEY", "").strip
  DATA_DIR = ENV.fetch("DATA_DIR", "").strip
  NUMBER_RE = /\A[A-Za-z0-9_-]{1,32}\z/
  SYMBOLS = { "USD" => "$", "EUR" => "€", "GBP" => "£", "AUD" => "A$", "CAD" => "C$", "JPY" => "¥", "INR" => "₹" }.freeze

  LOG = Logger.new($stdout, progname: "payments")
  LOG.formatter = proc { |sev, time, _, msg| "#{time.utc.iso8601} #{sev} #{msg}\n" }

  def self.boot
    Store.load
    Queue.start
  end

  # --- cards ----------------------------------------------------------------------------

  module Card
    # Published test card numbers (Stripe's), which are the only ones accepted.
    TEST_CARDS = %w[
      4242424242424242 4000056655665556 5555555555554444 2223003122003222 5200828282828210
      5105105105105100 378282246310005 371449635398431 6011111111111117 6011000990139424
      3056930009020004 36227206271667 3566002020360505 6200000000000005
    ].freeze
    DECLINES = {
      "4000000000000002" => "Your card was declined.",
      "4000000000009995" => "Your card has insufficient funds.",
      "4000000000000069" => "Your card has expired.",
      "4000000000000127" => "Your card's security code is incorrect.",
    }.freeze

    def self.luhn?(digits)
      sum = digits.reverse.each_char.each_with_index.sum do |ch, i|
        d = ch.to_i
        d *= 2 if i.odd?
        d > 9 ? d - 9 : d
      end
      (sum % 10).zero?
    end

    def self.brand(digits)
      case digits
      when /\A4/ then "Visa"
      when /\A(5[1-5]|2(2[2-9][1-9]|2[3-9]|[3-6]|7[01]|720))/ then "Mastercard"
      when /\A3[47]/ then "Amex"
      when /\A(6011|65|64[4-9])/ then "Discover"
      when /\A(36|30[0-5]|38|39)/ then "Diners"
      when /\A35/ then "JCB"
      when /\A62/ then "UnionPay"
      else "Card"
      end
    end

    # check returns [card, errors]: card is {brand:, last4:} when the test charge goes
    # through. The full number is only ever held in this method's locals.
    def self.check(number:, exp:, cvc:, name:)
      errors = []
      digits = number.to_s.gsub(/[\s-]/, "")
      errors << "Enter the name on the card." if name.to_s.strip.empty?
      if digits !~ /\A\d{12,19}\z/ || !luhn?(digits)
        errors << "That card number isn't valid."
      end
      brand = brand(digits)
      exp = exp.to_s.strip
      m = exp.match(%r{\A(\d{1,2})\s*/\s*(\d{2}|\d{4})\z}) || exp.match(/\A(\d{2})(\d{2})\z/)
      if !m || !(1..12).cover?(m[1].to_i)
        errors << "Enter the expiry as MM / YY."
      else
        year = m[2].length == 2 ? 2000 + m[2].to_i : m[2].to_i
        errors << "That card has expired." if Date.new(year, m[1].to_i, -1) < Date.today
      end
      want = brand == "Amex" ? 4 : 3
      errors << "Enter the #{want}-digit security code." unless cvc.to_s.strip.match?(/\A\d{#{want}}\z/)
      return [nil, errors] unless errors.empty?
      return [nil, [DECLINES[digits]]] if DECLINES.key?(digits)
      unless TEST_CARDS.include?(digits)
        return [nil, ["Test mode: only test cards are accepted, for example 4242 4242 4242 4242."]]
      end
      [{ brand: brand, last4: digits[-4..] }, []]
    end
  end

  # --- invoices -------------------------------------------------------------------------

  module Invoices
    class Unavailable < StandardError; end

    def self.configured? = !INVOICES_URL.empty?

    # find returns the invoice hash, or nil when there's no such invoice.
    def self.find(number)
      raise Unavailable, "INVOICES_URL is not set" unless configured?
      res = get("/api/invoices/#{URI.encode_www_form_component(number)}")
      return nil if res.code == "404"
      raise Unavailable, "invoices answered #{res.code}" unless res.code == "200"
      JSON.parse(res.body)
    rescue JSON::ParserError, SystemCallError, Timeout::Error, IOError, SocketError, Net::HTTPBadResponse => e
      raise Unavailable, e.message
    end

    def self.healthy?
      configured? && get("/healthz").code == "200"
    rescue StandardError
      false
    end

    def self.get(path)
      uri = URI(INVOICES_URL + path)
      Net::HTTP.start(uri.host, uri.port, use_ssl: uri.scheme == "https", open_timeout: 3, read_timeout: 5) do |http|
        http.get(uri.request_uri, "accept" => "application/json")
      end
    end
  end

  # --- queue ----------------------------------------------------------------------------

  module Queue
    @lock = Mutex.new
    @conn = nil
    @channel = nil
    @error = nil

    class << self
      attr_reader :error

      def configured? = !AMQP_URL.empty?

      def connected? = !!(@conn && !@conn.closed?)

      # start connects in the background and keeps the connection up (checking every few
      # seconds), so the web server comes up at once and survives broker restarts.
      def start
        return unless configured?
        Thread.new do
          started = Time.now
          loop do
            unless connected?
              begin
                @lock.synchronize { connect }
              rescue StandardError => e
                @error = e.message
                waited = (Time.now - started).round
                LOG.warn("rabbitmq not connected (#{waited}s since start): #{e.message}")
              end
            end
            sleep(connected? || Time.now - started < 90 ? 2 : 10)
          end
        end
      end

      # connect opens the connection and a confirm-mode channel and declares the queue.
      # Callers hold @lock.
      def connect
        @conn&.close rescue nil
        @conn = AMQP::Client.new(AMQP_URL, heartbeat: 30, connection_name: "payments").connect
        @channel = @conn.channel
        @channel.confirm_select
        # Durable, no extra arguments: billing-mailer declares it the same way.
        @channel.queue_declare(QUEUE, durable: true)
        @error = nil
        LOG.info("connected to rabbitmq, publishing to queue #{QUEUE}")
      end

      def status
        return "not configured (AMQP_URL is not set)" unless configured?
        return "ok" if connected?
        @error ? "error: #{@error}" : "connecting"
      end

      # publish sends the payment persistently and waits for the broker to confirm it.
      # A stale connection gets one reconnect before giving up.
      def publish(payment)
        body = JSON.generate(payment)
        @lock.synchronize do
          attempts = 0
          begin
            attempts += 1
            connect unless connected?
            ok = @channel.basic_publish_confirm(body, exchange: "", routing_key: QUEUE, persistent: true,
                                                      content_type: "application/json", message_id: payment[:payment_id],
                                                      type: "payment.accepted")
            raise "the broker did not confirm the payment" unless ok
          rescue StandardError => e
            @error = e.message
            @conn&.close rescue nil
            @conn = nil
            retry if attempts < 2
            raise "the payment queue is unavailable: #{e.message}"
          end
        end
      end
    end
  end

  # --- recent payments ------------------------------------------------------------------

  # Store keeps the payments this instance accepted, newest first: in memory, and in
  # DATA_DIR/payments.json when a volume is mounted. Card data is brand and last4 only.
  module Store
    KEEP = 200
    @lock = Mutex.new
    @payments = []

    class << self
      def path = DATA_DIR.empty? ? nil : File.join(DATA_DIR, "payments.json")

      def load
        return unless path && File.exist?(path)
        @payments = JSON.parse(File.read(path), symbolize_names: true)
        LOG.info("loaded #{@payments.size} recent payments from #{path}")
      rescue StandardError => e
        LOG.warn("could not read #{path}: #{e.message}")
      end

      def add(payment)
        @lock.synchronize do
          @payments.unshift(payment)
          @payments = @payments.first(KEEP)
          save
        end
      end

      def all = @lock.synchronize { @payments.dup }
      def find(id) = all.find { |p| p[:payment_id] == id }
      def by_token(token) = all.find { |p| p[:token] == token }
      def for_invoice(number) = all.find { |p| p[:invoice_number] == number }

      def save
        return unless path
        FileUtils.mkdir_p(DATA_DIR)
        tmp = "#{path}.tmp"
        File.write(tmp, JSON.generate(@payments))
        File.rename(tmp, path)
      rescue StandardError => e
        LOG.warn("could not write #{path}: #{e.message}")
      end
    end
  end

  # --- web ------------------------------------------------------------------------------

  module View
    include ERB::Util

    def money(amount, currency)
      whole, frac = format("%.2f", amount.to_f).split(".")
      s = "#{whole.reverse.scan(/\d{1,3}/).join(",").reverse}.#{frac}"
      SYMBOLS[currency] ? "#{SYMBOLS[currency]}#{s}" : "#{s} #{currency}"
    end

    def stripe_mode
      return nil if STRIPE_KEY.empty?
      "…#{STRIPE_KEY[-4..] || STRIPE_KEY}"
    end

    def when_text(iso)
      Time.parse(iso).utc.strftime("%d %b %Y %H:%M UTC")
    rescue StandardError
      iso.to_s
    end

    def layout(title, body)
      key = stripe_mode
      <<~HTML
        <!doctype html>
        <html lang="en">
        <head>
        <meta charset="utf-8">
        <meta name="viewport" content="width=device-width, initial-scale=1">
        <title>#{h(title)} · Acme Payments</title>
        <style>
        :root{--brand:#2563eb;--brand-dark:#1d4ed8;--soft:#eff6ff;--ink:#0f172a;--muted:#64748b;--line:#e2e8f0;--bad:#b91c1c;--ok:#15803d}
        *{box-sizing:border-box}
        body{margin:0;font:15px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:#f1f5f9}
        a{color:var(--brand)}
        header{background:var(--brand);color:#fff}
        header .wrap{display:flex;justify-content:space-between;align-items:center;gap:12px;flex-wrap:wrap;padding-top:12px;padding-bottom:12px}
        header a{color:#fff;text-decoration:none;font-weight:700;font-size:18px}
        .wrap{max-width:960px;margin:0 auto;padding:0 16px}
        .test{background:#fef3c7;color:#92400e;border-radius:999px;padding:3px 10px;font-size:12px;font-weight:700;letter-spacing:.03em}
        main{padding:28px 0 48px}
        .narrow{max-width:460px;margin:0 auto}
        .card{background:#fff;border:1px solid var(--line);border-radius:12px;padding:22px;box-shadow:0 1px 2px rgba(15,23,42,.04)}
        h1{font-size:22px;margin:0 0 4px}h2{font-size:16px;margin:26px 0 10px}
        .muted{color:var(--muted)}
        .amount{font-size:34px;font-weight:700;letter-spacing:-.02em;margin:6px 0}
        label{display:block;font-weight:600;font-size:13px;margin:14px 0 4px}
        input{width:100%;font:inherit;font-size:16px;padding:10px 12px;border:1px solid #cbd5e1;border-radius:8px;background:#fff;color:var(--ink)}
        input:focus{outline:2px solid #93c5fd;border-color:var(--brand)}
        .two{display:grid;grid-template-columns:1fr 1fr;gap:12px}
        .btn{display:block;width:100%;margin-top:20px;background:var(--brand);color:#fff;border:0;border-radius:8px;padding:12px;font:inherit;font-weight:700;font-size:16px;cursor:pointer;text-align:center;text-decoration:none}
        .btn:hover{background:var(--brand-dark)}
        .errors{background:#fef2f2;border:1px solid #fecaca;color:var(--bad);border-radius:8px;padding:10px 14px;margin:14px 0}
        .errors ul{margin:0;padding-left:18px}
        .note{background:var(--soft);border:1px solid #bfdbfe;color:#1e3a8a;border-radius:8px;padding:10px 14px;margin:14px 0;font-size:14px}
        .ok{color:var(--ok)}
        .check{width:52px;height:52px;border-radius:50%;background:#dcfce7;color:var(--ok);display:flex;align-items:center;justify-content:center;font-size:28px;margin-bottom:10px}
        table{width:100%;border-collapse:collapse}
        th,td{text-align:left;padding:10px 12px;border-bottom:1px solid var(--line)}
        th{font-size:12px;text-transform:uppercase;letter-spacing:.04em;color:var(--muted);font-weight:600}
        tr:last-child td{border-bottom:0}
        .num{text-align:right;white-space:nowrap}
        .tablewrap{overflow-x:auto;background:#fff;border:1px solid var(--line);border-radius:12px}
        dl{display:grid;grid-template-columns:auto 1fr;gap:6px 16px;margin:16px 0 0}dt{color:var(--muted)}dd{margin:0;text-align:right;font-weight:500;word-break:break-all}
        .status{display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:12px;margin-bottom:20px}
        .status .card{padding:14px}
        .k{font-size:12px;color:var(--muted);text-transform:uppercase;letter-spacing:.04em}
        .empty{text-align:center;color:var(--muted);padding:32px}
        code{font-size:13px;background:#f1f5f9;padding:1px 5px;border-radius:4px}
        </style>
        </head>
        <body>
        <header><div class="wrap"><a href="/">Acme Payments</a><span class="test">TEST MODE#{key ? " · key #{h(key)}" : ""}</span></div></header>
        <main><div class="wrap">#{body}</div></main>
        </body>
        </html>
      HTML
    end
  end

  class App
    include View

    def call(env)
      req = Rack::Request.new(env)
      route(req)
    rescue StandardError => e
      # Only the class and message: never the request parameters (they hold card data).
      LOG.error("#{req&.request_method} #{req&.path}: #{e.class}: #{e.message}")
      html(500, layout("Something went wrong", %(<div class="card narrow empty"><h1>Something went wrong</h1><p>Nothing was charged. Please try again.</p></div>)))
    end

    def route(req)
      path = req.path_info
      get = req.get? || req.head?
      if get && path == "/" then home
      elsif get && path == "/healthz" then healthz
      elsif get && path == "/pay"
        n = req.params["invoice"].to_s.strip
        n.match?(NUMBER_RE) ? redirect("/pay/#{n}") : home(lookup_error: "Enter an invoice number like INV-1002.")
      elsif (m = path.match(%r{\A/pay/([^/]+)\z}))
        number = URI.decode_www_form_component(m[1])
        if get then checkout(number)
        elsif req.post? then pay(number, req)
        else html(405, "Method not allowed")
        end
      elsif get && (m = path.match(%r{\A/receipts/([A-Za-z0-9_]+)\z})) then receipt(m[1])
      else html(404, layout("Not found", %(<div class="card narrow empty"><h1>Not found</h1><p><a href="/">Go to payments</a></p></div>)))
      end
    end

    # --- pages ---

    def home(lookup_error: nil)
      payments = Store.all
      rows = payments.map do |p|
        <<~ROW
          <tr><td><a href="/receipts/#{h(p[:payment_id])}"><code>#{h(p[:payment_id])}</code></a></td>
          <td>#{h(p[:invoice_number])}<div class="muted" style="font-size:13px">#{h(p[:customer_name])}</div></td>
          <td>#{h(p[:card_brand])} •••• #{h(p[:card_last4])}</td>
          <td>#{h(when_text(p[:accepted_at]))}</td>
          <td class="num">#{h(money(p[:amount], p[:currency]))}</td></tr>
        ROW
      end.join
      key = stripe_mode
      body = <<~HTML
        <h1>Payments</h1>
        <p class="muted">Card payments for Acme invoices, in test mode: nothing is charged and only test cards work.</p>
        <div class="status">
          <div class="card"><div class="k">Payment queue</div>#{h(Queue.status)}<div class="muted" style="font-size:13px">queue <code>#{h(QUEUE)}</code></div></div>
          <div class="card"><div class="k">Invoices service</div>#{Invoices.configured? ? h(INVOICES_URL) : "not configured (INVOICES_URL is not set)"}</div>
          <div class="card"><div class="k">Stripe</div>#{key ? "Key configured (#{h(key)}) · test mode, no calls made" : "No key set · built-in test mode"}</div>
        </div>
        <form class="card" method="get" action="/pay" style="margin-bottom:20px">
          <label for="invoice" style="margin-top:0">Pay an invoice</label>
          #{lookup_error ? %(<div class="errors">#{h(lookup_error)}</div>) : ""}
          <div style="display:flex;gap:10px"><input id="invoice" name="invoice" placeholder="INV-1002" required pattern="[A-Za-z0-9_-]{1,32}">
          <button class="btn" style="width:auto;margin:0;padding:10px 18px">Continue</button></div>
        </form>
        <h2>Recent payments</h2>
        #{payments.empty? ? %(<div class="card empty">No payments yet. Open an invoice's pay link to make one.</div>) :
          %(<div class="tablewrap"><table><thead><tr><th>Payment</th><th>Invoice</th><th>Card</th><th>When</th><th class="num">Amount</th></tr></thead><tbody>#{rows}</tbody></table></div>)}
      HTML
      html(200, layout("Payments", body))
    end

    def checkout(number, errors: [], form: {}, status: 200)
      return not_found_invoice(number) unless number.match?(NUMBER_RE)
      inv = Invoices.find(number)
      return not_found_invoice(number) unless inv
      pending = Store.for_invoice(number)
      head = <<~HTML
        <div class="muted">Invoice #{h(inv["number"])} · #{h(inv["customer_name"])}</div>
      HTML
      if inv["status"] == "paid"
        return html(200, layout("Paid", %(<div class="narrow card">#{head}<div class="check">✓</div><h1>This invoice is paid</h1><p class="muted">Nothing more is due on #{h(inv["number"])}. Thank you.</p>#{pending ? %(<a href="/receipts/#{h(pending[:payment_id])}">View receipt</a>) : ""}</div>)))
      end
      unless inv["payable"]
        why = inv["status"] == "void" ? "This invoice was cancelled." : "This invoice isn't ready for payment yet."
        return html(409, layout("Can't pay", %(<div class="narrow card">#{head}<h1>Nothing to pay</h1><p class="muted">#{why}</p></div>)))
      end
      if pending && errors.empty?
        return html(200, layout("Processing", %(<div class="narrow card">#{head}<h1>Payment received</h1><p>A payment of #{h(money(pending[:amount], pending[:currency]))} was submitted #{h(when_text(pending[:accepted_at]))} and is being recorded. The invoice updates in a moment.</p><p><a href="/receipts/#{h(pending[:payment_id])}">View receipt</a></p></div>)))
      end
      token = form["token"].to_s.match?(/\A[a-f0-9]{32}\z/) ? form["token"] : SecureRandom.hex(16)
      body = <<~HTML
        <div class="narrow">
        <form class="card" method="post" action="/pay/#{h(inv["number"])}" autocomplete="on">
          #{head}
          <div class="amount">#{h(money(inv["amount_due"], inv["currency"]))}</div>
          <div class="muted" style="font-size:14px">Due #{h(inv["due_date"])}</div>
          <div class="note">Test mode: use <strong>4242 4242 4242 4242</strong>, any future expiry and any 3-digit code. <span class="muted">4000 0000 0000 0002 is declined.</span></div>
          #{errors.empty? ? "" : %(<div class="errors" role="alert"><ul>#{errors.map { |e| "<li>#{h(e)}</li>" }.join}</ul></div>)}
          <input type="hidden" name="token" value="#{h(token)}">
          <label for="name">Name on card</label>
          <input id="name" name="name" autocomplete="cc-name" value="#{h(form["name"])}" required maxlength="100">
          <label for="number">Card number</label>
          <input id="number" name="number" inputmode="numeric" autocomplete="cc-number" placeholder="1234 1234 1234 1234" required maxlength="23">
          <div class="two">
            <div><label for="exp">Expiry</label><input id="exp" name="exp" autocomplete="cc-exp" placeholder="MM / YY" value="#{h(form["exp"])}" required maxlength="7"></div>
            <div><label for="cvc">Security code</label><input id="cvc" name="cvc" inputmode="numeric" autocomplete="cc-csc" placeholder="CVC" required maxlength="4"></div>
          </div>
          <button class="btn">Pay #{h(money(inv["amount_due"], inv["currency"]))}</button>
          <p class="muted" style="font-size:12px;text-align:center;margin:12px 0 0">Only the card brand and last 4 digits are kept.</p>
        </form>
        </div>
        <script>
        (function(){var n=document.getElementById('number');n.addEventListener('input',function(){var d=n.value.replace(/\\D/g,'').slice(0,19);n.value=d.replace(/(.{4})/g,'$1 ').trim()});
        var e=document.getElementById('exp');e.addEventListener('input',function(ev){if(ev.inputType&&ev.inputType.indexOf('delete')===0)return;var d=e.value.replace(/\\D/g,'').slice(0,4);e.value=d.length>2?d.slice(0,2)+' / '+d.slice(2):d});
        document.querySelector('form[method=post]').addEventListener('submit',function(){var b=this.querySelector('button');setTimeout(function(){b.disabled=true;b.textContent='Processing…'},0)})})();
        </script>
      HTML
      html(status, layout("Pay #{inv["number"]}", body))
    rescue Invoices::Unavailable => e
      LOG.warn("invoice lookup failed for #{number}: #{e.message}")
      html(503, layout("Unavailable", %(<div class="narrow card"><h1>Invoices are unavailable</h1><p class="muted">We couldn't look up #{h(number)} right now. Nothing was charged; please try again in a moment.</p></div>)))
    end

    def pay(number, req)
      return not_found_invoice(number) unless number.match?(NUMBER_RE)
      params = req.POST
      token = params["token"].to_s
      if (done = Store.by_token(token))
        return redirect("/receipts/#{done[:payment_id]}") # a double submit
      end
      form = { "token" => token, "name" => params["name"].to_s[0, 100], "exp" => params["exp"].to_s[0, 7] }
      inv = Invoices.find(number)
      return not_found_invoice(number) unless inv
      return checkout(number) unless inv["payable"] && !Store.for_invoice(number)

      card, errors = Card.check(number: params["number"], exp: params["exp"], cvc: params["cvc"], name: params["name"])
      if card.nil?
        LOG.info("card rejected for #{number}: #{errors.join(" ")}")
        return checkout(number, errors: errors, form: form, status: 422)
      end

      payment = {
        payment_id: "pay_#{SecureRandom.hex(10)}",
        invoice_number: inv["number"],
        amount: inv["amount_due"],
        currency: inv["currency"],
        card_brand: card[:brand],
        card_last4: card[:last4],
        accepted_at: Time.now.utc.iso8601,
      }
      begin
        Queue.publish(payment)
      rescue StandardError => e
        LOG.error("could not publish payment for #{number}: #{e.message}")
        return checkout(number, errors: ["We couldn't submit the payment (#{e.message}). Nothing was charged; please try again."],
                                form: form, status: 503)
      end
      Store.add(payment.merge(token: token, customer_name: inv["customer_name"]))
      LOG.info("payment #{payment[:payment_id]} accepted for #{number}: #{payment[:amount]} #{payment[:currency]}, #{card[:brand]} ending #{card[:last4]}")
      redirect("/receipts/#{payment[:payment_id]}")
    rescue Invoices::Unavailable
      checkout(number)
    end

    def receipt(id)
      p = Store.find(id)
      unless p
        return html(404, layout("Not found", %(<div class="narrow card empty"><h1>Receipt not found</h1><p>This instance doesn't know payment #{h(id)}.</p><p><a href="/">Recent payments</a></p></div>)))
      end
      body = <<~HTML
        <div class="narrow card">
          <div class="check">✓</div>
          <h1>Payment accepted</h1>
          <p class="muted">Thanks#{p[:customer_name] ? ", #{h(p[:customer_name])}" : ""}. A receipt is on its way by email and the invoice is marked paid in a moment.</p>
          <div class="amount">#{h(money(p[:amount], p[:currency]))}</div>
          <dl>
            <dt>Invoice</dt><dd>#{h(p[:invoice_number])}</dd>
            <dt>Card</dt><dd>#{h(p[:card_brand])} •••• #{h(p[:card_last4])}</dd>
            <dt>Date</dt><dd>#{h(when_text(p[:accepted_at]))}</dd>
            <dt>Reference</dt><dd><code>#{h(p[:payment_id])}</code></dd>
          </dl>
          <a class="btn" href="/" style="background:#fff;color:var(--brand);border:1px solid #bfdbfe">Done</a>
        </div>
      HTML
      html(200, layout("Receipt", body))
    end

    def not_found_invoice(number)
      html(404, layout("Invoice not found", %(<div class="narrow card"><h1>Invoice not found</h1><p class="muted">There's no invoice #{h(number)}. Check the link you were sent.</p><p><a href="/">Payments home</a></p></div>)))
    end

    def healthz
      amqp = Queue.status
      invoices = Invoices.configured? ? (Invoices.healthy? ? "ok" : "unreachable") : "not configured"
      ok = amqp == "ok" && invoices == "ok"
      [ok ? 200 : 503, { "content-type" => "application/json", "cache-control" => "no-store" },
       [JSON.generate(ok: ok, checks: { amqp: amqp, invoices: invoices, stripe: STRIPE_KEY.empty? ? "test mode (no key)" : "test mode (key #{stripe_mode})" })]]
    end

    # --- helpers ---

    def html(status, body)
      [status, { "content-type" => "text/html; charset=utf-8", "cache-control" => "no-store" }, [body]]
    end

    def redirect(to)
      [303, { "location" => to, "content-type" => "text/plain" }, ["See #{to}"]]
    end
  end
end
