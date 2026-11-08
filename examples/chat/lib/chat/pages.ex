defmodule Chat.Pages do
  @moduledoc "Server-rendered HTML. Every user-supplied string goes through `e/1`."

  defp e(nil), do: ""
  defp e(s), do: s |> to_string() |> Plug.HTML.html_escape()

  @errors %{
    "room" => "Room names use 1-30 letters, digits or dashes (like “design-review”).",
    "nick" => "Pick a nickname first: 1-24 characters.",
    "message" => "Messages need some text and can be at most 500 characters."
  }

  defp alert(nil), do: ""

  defp alert(key) do
    case @errors[key] do
      nil -> ""
      msg -> ~s(<p class="alert" role="alert">#{e(msg)}</p>)
    end
  end

  def index(rooms, nick, error) do
    list =
      if rooms == [] do
        ~s(<p class="empty">No rooms yet. Start one below.</p>)
      else
        items =
          Enum.map_join(rooms, "", fn r ->
            last =
              case r.last do
                nil -> ~s(<span class="muted">No messages yet</span>)
                m -> ~s(<span class="muted"><strong>#{e(m.nick)}:</strong> #{e(truncate(m.body, 80))}</span>)
              end

            ~s(<li><a href="/r/#{e(r.name)}"><span class="room-name">##{e(r.name)}</span>#{online_badge(r.online)}<br>#{last}</a></li>)
          end)

        ~s(<ul class="rooms">#{items}</ul>)
      end

    layout("Rooms", """
    #{alert(error)}
    <section class="card">
      <h1>Rooms</h1>
      #{list}
    </section>
    <section class="card">
      <h2>Join or create a room</h2>
      <form method="get" action="/join" class="row">
        <input name="room" placeholder="e.g. design-review" required maxlength="30" pattern="[A-Za-z0-9][A-Za-z0-9 _-]{0,29}" aria-label="Room name">
        <button class="btn" type="submit">Go</button>
      </form>
    </section>
    #{nick_card(nick, "/")}
    """)
  end

  def room(room, messages, presence, nick, error) do
    msgs =
      if messages == [] do
        ~s(<li class="empty" id="empty">No messages yet. Say hello!</li>)
      else
        Enum.map_join(messages, "", &message_li/1)
      end

    composer =
      if nick do
        """
        <form method="post" action="/r/#{e(room)}/messages" id="composer" class="composer">
          <input name="body" id="body" required maxlength="500" autocomplete="off" placeholder="Message ##{e(room)} as #{e(nick)}" aria-label="Message">
          <button class="btn" type="submit">Send</button>
        </form>
        <p class="muted small"><span id="status">Live updates need JavaScript; without it, <a href="/r/#{e(room)}">refresh</a> to see new messages.</span> · You are <strong>#{e(nick)}</strong> (<a href="#nick">change</a>)</p>
        """
      else
        ""
      end

    layout("##{room}", """
    #{alert(error)}
    <section class="card chat">
      <div class="chat-head">
        <h1>##{e(room)}</h1>
        <span class="online" id="online" title="#{e(Enum.join(presence.nicks, ", "))}">#{presence.online} online</span>
      </div>
      <ul class="messages" id="messages">#{msgs}</ul>
      #{composer}
    </section>
    #{nick_card(nick, "/r/" <> room)}
    #{if nick, do: script(room), else: ""}
    """)
  end

  def not_found do
    layout("Not found", ~s(<section class="card"><h1>Page not found</h1><p><a href="/">Back to the rooms</a></p></section>))
  end

  defp message_li(m) do
    ~s(<li data-id="#{m.id}"><span class="who">#{e(m.nick)}</span> <time datetime="#{e(m.at)}">#{e(short_time(m.at))}</time><div class="body">#{e(m.body)}</div></li>)
  end

  defp nick_card(nick, return_to) do
    title = if nick, do: "Change your nickname", else: "Choose a nickname to chat"

    """
    <section class="card" id="nick">
      <h2>#{title}</h2>
      <form method="post" action="/nick" class="row">
        <input type="hidden" name="return_to" value="#{e(return_to)}">
        <input name="nick" value="#{e(nick)}" required maxlength="24" placeholder="Your nickname" aria-label="Nickname">
        <button class="btn" type="submit">Save</button>
      </form>
      <p class="muted small">No account needed. Your nickname is kept in a cookie on this device.</p>
    </section>
    """
  end

  defp online_badge(0), do: ""
  defp online_badge(n), do: ~s( <span class="online">#{n} online</span>)

  defp truncate(s, n), do: if(String.length(s) > n, do: String.slice(s, 0, n) <> "…", else: s)

  defp short_time(iso) do
    case DateTime.from_iso8601(iso) do
      {:ok, dt, _} -> Calendar.strftime(dt, "%H:%M UTC")
      _ -> iso
    end
  end

  # Progressive enhancement: live messages and presence over a WebSocket; the form posts
  # over the socket when it's open and falls back to a normal POST when it isn't.
  defp script(room) do
    room_json = Jason.encode!(room)

    """
    <script>
    (function () {
      var room = #{room_json};
      var list = document.getElementById("messages");
      var form = document.getElementById("composer");
      var input = document.getElementById("body");
      var online = document.getElementById("online");
      var status = document.getElementById("status");
      var ws = null, retry = 0, pinger = null;

      function fmt(iso) {
        var d = new Date(iso);
        return isNaN(d) ? iso : d.toLocaleTimeString([], {hour: "2-digit", minute: "2-digit"});
      }
      function localizeTimes(root) {
        root.querySelectorAll("time[datetime]").forEach(function (t) { t.textContent = fmt(t.getAttribute("datetime")); });
      }
      function nearBottom() { return list.scrollHeight - list.scrollTop - list.clientHeight < 80; }
      function scrollDown() { list.scrollTop = list.scrollHeight; }
      function render(m) {
        var li = document.createElement("li");
        li.dataset.id = m.id;
        var who = document.createElement("span"); who.className = "who"; who.textContent = m.nick;
        var t = document.createElement("time"); t.setAttribute("datetime", m.at); t.textContent = fmt(m.at);
        var body = document.createElement("div"); body.className = "body"; body.textContent = m.body;
        li.appendChild(who); li.appendChild(document.createTextNode(" ")); li.appendChild(t); li.appendChild(body);
        return li;
      }
      function add(m) {
        if (list.querySelector('li[data-id="' + m.id + '"]')) return;
        var empty = document.getElementById("empty"); if (empty) empty.remove();
        var stick = nearBottom();
        list.appendChild(render(m));
        while (list.children.length > 100) list.removeChild(list.firstChild);
        if (stick) scrollDown();
      }
      function setStatus(text) { status.textContent = text; }

      function connect() {
        var proto = location.protocol === "https:" ? "wss:" : "ws:";
        ws = new WebSocket(proto + "//" + location.host + "/r/" + encodeURIComponent(room) + "/ws");
        ws.onopen = function () {
          retry = 0; setStatus("Live");
          pinger = setInterval(function () { if (ws.readyState === 1) ws.send('{"type":"ping"}'); }, 25000);
        };
        ws.onmessage = function (ev) {
          var d = JSON.parse(ev.data);
          if (d.type === "history") {
            list.textContent = "";
            if (d.messages.length === 0) {
              var li = document.createElement("li"); li.className = "empty"; li.id = "empty";
              li.textContent = "No messages yet. Say hello!"; list.appendChild(li);
            }
            d.messages.forEach(function (m) { list.appendChild(render(m)); });
            scrollDown();
          } else if (d.type === "message") {
            add(d);
          } else if (d.type === "presence") {
            online.textContent = d.online + " online";
            online.title = d.nicks.join(", ");
          } else if (d.type === "error") {
            setStatus(d.error);
          }
        };
        ws.onclose = function () {
          clearInterval(pinger);
          retry = Math.min(retry + 1, 6);
          setStatus("Reconnecting…");
          setTimeout(connect, 500 * Math.pow(2, retry - 1));
        };
      }

      form.addEventListener("submit", function (ev) {
        if (!ws || ws.readyState !== 1) return; // plain POST fallback
        ev.preventDefault();
        var text = input.value.trim();
        if (!text) return;
        ws.send(JSON.stringify({type: "message", body: text}));
        input.value = "";
        input.focus();
      });

      localizeTimes(document);
      scrollDown();
      setStatus("Connecting…");
      connect();
    })();
    </script>
    """
  end

  defp layout(title, content) do
    """
    <!doctype html>
    <html lang="en">
    <head>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <title>#{e(title)} · Globex Chat</title>
    <style>
    :root{--brand:#7c3aed;--brand-soft:#f3e8ff;--brand-dark:#5b21b6;--ink:#1f1530;--muted:#6b6280;--line:#e7e1f0;--bg:#faf8fd;--card:#fff;--err:#b42318;--err-bg:#fef3f2}
    @media (prefers-color-scheme:dark){:root{--brand:#a78bfa;--brand-soft:#2e1f4d;--brand-dark:#c4b5fd;--ink:#ede9f6;--muted:#a59cb8;--line:#33294a;--bg:#140f1f;--card:#1d1630;--err:#fda29b;--err-bg:#3a1513}}
    *{box-sizing:border-box}
    body{margin:0;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:var(--bg)}
    header{background:#7c3aed;color:#fff}
    .bar{max-width:820px;margin:0 auto;padding:12px 16px;display:flex;align-items:center;gap:12px}
    .logo{font-weight:700;color:#fff;text-decoration:none;font-size:18px;display:flex;align-items:center;gap:8px}
    .logo span{display:inline-grid;place-items:center;width:28px;height:28px;border-radius:8px;background:#fff;color:#7c3aed;font-weight:800}
    .bar nav{margin-left:auto}.bar nav a{color:#fff;text-decoration:none;opacity:.9}
    main{max-width:820px;margin:0 auto;padding:20px 16px 48px}
    h1{font-size:24px;margin:0}h2{font-size:18px;margin:0 0 10px}
    a{color:var(--brand)}
    .card{background:var(--card);border:1px solid var(--line);border-radius:14px;padding:18px;margin-bottom:16px}
    .card>h1{margin-bottom:12px}
    .row{display:flex;gap:8px}
    input{flex:1;min-width:0;padding:10px 12px;font:inherit;border:1px solid var(--line);border-radius:10px;background:var(--bg);color:var(--ink)}
    input:focus{outline:2px solid var(--brand);outline-offset:1px;border-color:transparent}
    .btn{background:#7c3aed;color:#fff;border:0;border-radius:10px;padding:10px 16px;font:inherit;font-weight:600;cursor:pointer}
    .btn:hover{background:#6d28d9}
    .muted{color:var(--muted)}.small{font-size:13px;margin:8px 0 0}
    .alert{background:var(--err-bg);color:var(--err);padding:10px 14px;border-radius:10px}
    .empty{color:var(--muted);text-align:center;padding:20px;list-style:none}
    .rooms{list-style:none;margin:0;padding:0}
    .rooms li{border-top:1px solid var(--line)}.rooms li:first-child{border-top:0}
    .rooms a{display:block;padding:12px 4px;text-decoration:none;color:inherit}
    .rooms a:hover .room-name{text-decoration:underline}
    .room-name{font-weight:700;color:var(--brand)}
    .online{display:inline-block;background:var(--brand-soft);color:var(--brand-dark);font-size:12px;font-weight:700;padding:2px 8px;border-radius:999px;white-space:nowrap}
    .chat-head{display:flex;align-items:center;justify-content:space-between;gap:12px;margin-bottom:10px}
    .messages{list-style:none;margin:0 0 12px;padding:4px 0;max-height:60vh;min-height:200px;overflow-y:auto;border-top:1px solid var(--line);border-bottom:1px solid var(--line)}
    .messages li{padding:8px 4px}
    .who{font-weight:700}
    time{color:var(--muted);font-size:12px;margin-left:4px}
    .body{white-space:pre-wrap;overflow-wrap:anywhere}
    .composer{display:flex;gap:8px}
    </style>
    </head>
    <body>
    <header><div class="bar"><a class="logo" href="/"><span>G</span>Globex Chat</a><nav><a href="/">Rooms</a></nav></div></header>
    <main>
    #{content}
    </main>
    </body>
    </html>
    """
  end
end
