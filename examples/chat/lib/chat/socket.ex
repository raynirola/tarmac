defmodule Chat.Socket do
  @moduledoc """
  One WebSocket connection in one room (WebSock behaviour, served by Bandit).

  Client → server: `{"type":"message","body":"…"}` and `{"type":"ping"}`.
  Server → client: `{"type":"history","messages":[…]}` on connect, then
  `{"type":"message", …}` for each new message and `{"type":"presence","online":n,"nicks":[…]}`.
  """
  @behaviour WebSock

  # At most this many messages per connection in any 10-second window.
  @burst 8

  @impl true
  def init(%{room: room, nick: nick}) do
    Chat.Rooms.join(room, nick)
    history = %{type: "history", messages: Chat.Rooms.history(room)}
    {:push, {:text, Jason.encode!(history)}, %{room: room, nick: nick, sent: []}}
  end

  @impl true
  def handle_in({text, [opcode: :text]}, state) do
    case Jason.decode(text) do
      {:ok, %{"type" => "message", "body" => body}} when is_binary(body) ->
        now = System.monotonic_time(:millisecond)
        recent = Enum.filter(state.sent, &(&1 > now - 10_000))

        if length(recent) >= @burst do
          reply(%{type: "error", error: "Slow down a little."}, %{state | sent: recent})
        else
          case Chat.Rooms.post(state.room, state.nick, body) do
            {:ok, _msg} -> {:ok, %{state | sent: [now | recent]}}
            {:error, reason} -> reply(%{type: "error", error: reason}, state)
          end
        end

      {:ok, %{"type" => "ping"}} ->
        reply(%{type: "pong"}, state)

      _ ->
        reply(%{type: "error", error: "Unknown message."}, state)
    end
  end

  def handle_in(_other, state), do: {:ok, state}

  @impl true
  def handle_info({:chat_message, msg}, state), do: reply(Map.put(msg, :type, "message"), state)

  def handle_info({:presence, p}, state), do: reply(Map.put(p, :type, "presence"), state)

  def handle_info(_, state), do: {:ok, state}

  @impl true
  def terminate(_reason, _state), do: :ok

  defp reply(map, state), do: {:push, {:text, Jason.encode!(map)}, state}
end
