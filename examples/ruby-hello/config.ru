# A plain Rack app: Railpack runs it with `bundle exec rackup` on $PORT.
run lambda { |_env|
  [200, { "content-type" => "text/html" }, ["<h1>Hello from Ruby #{RUBY_VERSION}</h1><p>Deployed on tarmac.</p>"]]
}
