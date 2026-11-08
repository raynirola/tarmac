defmodule Chat.Rooms do
  @moduledoc """
  Owns the in-memory chat state.

  * History: an ETS table keyed by room name holding the last #{100} messages (newest
    first). Reads go straight to ETS; writes go through this process so they're ordered.
  * Presence: which WebSocket processes are in which room (monitored, so a dropped
    connection leaves the room even if it never said goodbye). Messages and presence
    changes are pushed to every connection in the room.

  Everything is lost on restart; a few sample messages are added at boot so it never
  looks empty.
  """
  use GenServer

  @table :chat_history
  @keep 100
  @name_re ~r/^[a-z0-9][a-z0-9-]{0,29}$/

  @type message :: %{id: integer, room: String.t(), nick: String.t(), body: String.t(), at: String.t()}

  def start_link(_), do: GenServer.start_link(__MODULE__, nil, name: __MODULE__)

  @doc "Lowercases and dashes a room name; returns {:ok, name} or :error."
  def normalize(name) when is_binary(name) do
    n =
      name
      |> String.trim()
      |> String.downcase()
      |> String.replace(~r/[\s_]+/u, "-")
      |> String.trim("-")

    if Regex.match?(@name_re, n), do: {:ok, n}, else: :error
  end

  def normalize(_), do: :error

  @doc "Validates a nickname: 1-24 printable characters after trimming."
  def valid_nick(nick) when is_binary(nick) do
    n = nick |> String.trim() |> String.replace(~r/\s+/u, " ")
    len = String.length(n)
    if len >= 1 and len <= 24 and String.printable?(n), do: {:ok, n}, else: :error
  end

  def valid_nick(_), do: :error

  @doc "Messages of a room, oldest first."
  @spec history(String.t()) :: [message]
  def history(room) do
    case :ets.lookup(@table, room) do
      [{^room, msgs}] -> Enum.reverse(msgs)
      [] -> []
    end
  end

  @doc "Posts a message and pushes it to everyone in the room."
  def post(room, nick, body) do
    body = body |> to_string() |> String.trim()

    cond do
      body == "" -> {:error, "Write something first."}
      String.length(body) > 500 -> {:error, "Messages can be at most 500 characters."}
      not String.valid?(body) -> {:error, "That message isn't valid text."}
      true -> GenServer.call(__MODULE__, {:post, room, nick, body})
    end
  end

  @doc "Joins the calling process to a room; returns the online count after joining."
  def join(room, nick), do: GenServer.call(__MODULE__, {:join, room, nick, self()})

  @doc "Online count and nicknames for one room."
  def presence(room), do: GenServer.call(__MODULE__, {:presence, room})

  @doc "All rooms with history or people in them, busiest/most recent first."
  def list, do: GenServer.call(__MODULE__, :list)

  @doc "True when the server and its table are alive (used by /healthz)."
  def alive? do
    pid = Process.whereis(__MODULE__)
    pid != nil and Process.alive?(pid) and :ets.whereis(@table) != :undefined
  end

  # ---- server

  @impl true
  def init(nil) do
    :ets.new(@table, [:named_table, :set, :protected, read_concurrency: true])
    seed()
    {:ok, %{members: %{}, monitors: %{}}}
  end

  @impl true
  def handle_call({:post, room, nick, body}, _from, state) do
    msg = %{
      id: System.unique_integer([:positive, :monotonic]),
      room: room,
      nick: nick,
      body: body,
      at: DateTime.utc_now() |> DateTime.truncate(:second) |> DateTime.to_iso8601()
    }

    store(msg)
    broadcast(state, room, {:chat_message, msg})
    {:reply, {:ok, msg}, state}
  end

  def handle_call({:join, room, nick, pid}, _from, state) do
    ref = Process.monitor(pid)
    members = Map.update(state.members, room, %{pid => nick}, &Map.put(&1, pid, nick))
    state = %{state | members: members, monitors: Map.put(state.monitors, ref, room)}
    announce(state, room)
    {:reply, map_size(members[room]), state}
  end

  def handle_call({:presence, room}, _from, state), do: {:reply, presence_of(state, room), state}

  def handle_call(:list, _from, state) do
    names = :ets.select(@table, [{{:"$1", :_}, [], [:"$1"]}]) ++ Map.keys(state.members)

    rooms =
      names
      |> Enum.uniq()
      |> Enum.map(fn name ->
        last = name |> history() |> List.last()
        %{name: name, online: presence_of(state, name).online, last: last}
      end)
      |> Enum.sort_by(fn r -> {r.online, (r.last && r.last.at) || ""} end, :desc)

    {:reply, rooms, state}
  end

  @impl true
  def handle_info({:DOWN, ref, :process, pid, _reason}, state) do
    case Map.pop(state.monitors, ref) do
      {nil, _} ->
        {:noreply, state}

      {room, monitors} ->
        room_members = state.members |> Map.get(room, %{}) |> Map.delete(pid)

        members =
          if room_members == %{},
            do: Map.delete(state.members, room),
            else: Map.put(state.members, room, room_members)

        state = %{state | members: members, monitors: monitors}
        announce(state, room)
        {:noreply, state}
    end
  end

  defp presence_of(state, room) do
    nicks = state.members |> Map.get(room, %{}) |> Map.values()
    %{online: length(nicks), nicks: nicks |> Enum.uniq() |> Enum.sort()}
  end

  defp announce(state, room), do: broadcast(state, room, {:presence, presence_of(state, room)})

  defp broadcast(state, room, payload) do
    for {pid, _nick} <- Map.get(state.members, room, %{}), do: send(pid, payload)
    :ok
  end

  defp store(msg) do
    msgs =
      case :ets.lookup(@table, msg.room) do
        [{_, msgs}] -> msgs
        [] -> []
      end

    :ets.insert(@table, {msg.room, Enum.take([msg | msgs], @keep)})
  end

  defp seed do
    now = DateTime.utc_now() |> DateTime.truncate(:second)

    [
      {"general", "Hank", "Morning, everyone! The new monorail schedule is posted on the wiki.", 52},
      {"general", "Mindy", "Thanks Hank. Is the 9:15 still running on Fridays?", 47},
      {"general", "Hank", "It is. And there are donuts in the east atrium.", 45},
      {"general", "Frank", "Has anyone seen my stapler?", 12},
      {"engineering", "Mindy", "Deploy of accounts v2 is done, sign-in looks healthy.", 30},
      {"engineering", "Arthur", "Nice. I'll point the dashboard at the new /api/me.", 26},
      {"random", "Frank", "Cypress Creek has the best sunsets. Not up for debate.", 90}
    ]
    |> Enum.each(fn {room, nick, body, mins_ago} ->
      store(%{
        id: System.unique_integer([:positive, :monotonic]),
        room: room,
        nick: nick,
        body: body,
        at: now |> DateTime.add(-mins_ago * 60, :second) |> DateTime.to_iso8601()
      })
    end)
  end
end
