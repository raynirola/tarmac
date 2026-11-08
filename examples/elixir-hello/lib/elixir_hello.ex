defmodule ElixirHello.Application do
  @moduledoc "Starts the HTTP listener on $PORT under a supervisor."
  use Application

  @impl true
  def start(_type, _args) do
    port = String.to_integer(System.get_env("PORT") || "4000")
    children = [{Task, fn -> ElixirHello.Server.listen(port) end}]
    Supervisor.start_link(children, strategy: :one_for_one, name: ElixirHello.Supervisor)
  end
end

defmodule ElixirHello.Server do
  @moduledoc "A minimal HTTP/1.1 server on :gen_tcp: answers every request with the hello page."
  require Logger

  @doc "Accepts connections on port forever, one process per connection."
  def listen(port) do
    {:ok, socket} = :gen_tcp.listen(port, [:binary, packet: :http_bin, active: false, reuseaddr: true])
    Logger.info("listening on #{port}")
    accept(socket)
  end

  defp accept(socket) do
    {:ok, client} = :gen_tcp.accept(socket)
    pid = spawn(fn -> serve(client) end)
    :gen_tcp.controlling_process(client, pid)
    accept(socket)
  end

  defp serve(client) do
    read_head(client)
    body = "<h1>Hello from Elixir #{System.version()}</h1><p>Deployed on tarmac.</p>"

    :gen_tcp.send(client, [
      "HTTP/1.1 200 OK\r\ncontent-type: text/html\r\ncontent-length: ",
      Integer.to_string(byte_size(body)),
      "\r\nconnection: close\r\n\r\n",
      body
    ])

    :gen_tcp.close(client)
  end

  # Reads the request line and headers, up to the blank line that ends them.
  defp read_head(client) do
    case :gen_tcp.recv(client, 0, 5_000) do
      {:ok, :http_eoh} -> :ok
      {:ok, _line} -> read_head(client)
      {:error, _} -> :ok
    end
  end
end
