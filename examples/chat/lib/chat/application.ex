defmodule Chat.Application do
  @moduledoc "Starts the room server (history + presence) and the Bandit HTTP/WebSocket listener."
  use Application
  require Logger

  @impl true
  def start(_type, _args) do
    port = Application.get_env(:chat, :port, 8080)

    children = [
      Chat.Rooms,
      {Bandit, plug: Chat.Router, scheme: :http, ip: {0, 0, 0, 0}, port: port}
    ]

    Logger.info("globex chat listening on 0.0.0.0:#{port}")
    Supervisor.start_link(children, strategy: :one_for_one, name: Chat.Supervisor)
  end
end
