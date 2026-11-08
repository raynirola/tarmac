import Config

# Read at boot (also inside a release): the port tarmac assigns.
config :chat, port: String.to_integer(System.get_env("PORT") || "8080")
