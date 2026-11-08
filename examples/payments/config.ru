# Acme Payments: a test-mode checkout. Railpack runs `bundle exec rackup` on $PORT.
require_relative "app"

$stdout.sync = true
Payments.boot
run Payments::App.new
