import Config

config :logger, :default_formatter, format: "$time [$level] $message\n"

# Bandit logs every request at :info in dev; keep production output quiet.
if config_env() == :prod do
  config :logger, level: :info
end
