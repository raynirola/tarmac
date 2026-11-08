defmodule Chat.Router do
  @moduledoc """
  Pages, the no-JS form fallback, the WebSocket upgrade and a small JSON API.

    GET  /                      rooms, online counts, join/create a room
    GET  /join?room=name        redirect to /r/name
    POST /nick                  set your nickname (cookie)
    GET  /r/:room               the room: history + form; JS upgrades it to live
    POST /r/:room/messages      post a message without JS (redirects back)
    GET  /r/:room/ws            WebSocket
    GET  /api/rooms             JSON list of rooms
    GET  /api/rooms/:room/messages   JSON history (last 100)
    GET  /healthz
  """
  use Plug.Router
  import Plug.Conn
  alias Chat.{Pages, Rooms}

  @nick_cookie "globex_chat_nick"

  plug :match
  plug Plug.Parsers, parsers: [:urlencoded], pass: ["*/*"], length: 16_000
  plug :fetch_cookies
  plug :fetch_query_params
  plug :dispatch

  get "/healthz" do
    alive = Rooms.alive?()
    status = if alive, do: 200, else: 503
    json(conn, status, %{ok: alive, checks: %{rooms: if(alive, do: "ok", else: "down")}})
  end

  get "/" do
    html(conn, 200, Pages.index(Rooms.list(), nick(conn), conn.query_params["error"]))
  end

  get "/join" do
    case Rooms.normalize(conn.query_params["room"]) do
      {:ok, room} -> redirect(conn, "/r/" <> room)
      :error -> redirect(conn, "/?error=room")
    end
  end

  post "/nick" do
    back = safe_path(conn.body_params["return_to"])

    case Rooms.valid_nick(conn.body_params["nick"]) do
      {:ok, nick} ->
        conn
        |> put_resp_cookie(@nick_cookie, Base.url_encode64(nick, padding: false),
          max_age: 60 * 60 * 24 * 180,
          same_site: "Lax",
          http_only: true,
          secure: https?(conn)
        )
        |> redirect(back)

      :error ->
        redirect(conn, add_query(back, "error=nick"))
    end
  end

  get "/r/:room" do
    with_room(conn, room, fn room ->
      html(conn, 200, Pages.room(room, Rooms.history(room), Rooms.presence(room), nick(conn), conn.query_params["error"]))
    end)
  end

  post "/r/:room/messages" do
    with_room(conn, room, fn room ->
      case nick(conn) do
        nil ->
          redirect(conn, "/r/#{room}?error=nick")

        nick ->
          case Rooms.post(room, nick, conn.body_params["body"] || "") do
            {:ok, _} -> redirect(conn, "/r/#{room}#composer")
            {:error, _} -> redirect(conn, "/r/#{room}?error=message#composer")
          end
      end
    end)
  end

  get "/r/:room/ws" do
    with_room(conn, room, fn room ->
      case nick(conn) do
        nil ->
          send_resp(conn, 403, "choose a nickname first")

        nick ->
          conn
          |> WebSockAdapter.upgrade(Chat.Socket, %{room: room, nick: nick}, timeout: 70_000)
          |> halt()
      end
    end)
  end

  get "/api/rooms" do
    rooms = Enum.map(Rooms.list(), fn r -> %{name: r.name, online: r.online, last_message: r.last} end)
    json(conn, 200, %{rooms: rooms})
  end

  get "/api/rooms/:room/messages" do
    case Rooms.normalize(room) do
      {:ok, room} -> json(conn, 200, %{room: room, messages: Rooms.history(room)})
      :error -> json(conn, 400, %{error: "invalid room name"})
    end
  end

  match _ do
    html(conn, 404, Pages.not_found())
  end

  # ---- helpers

  defp with_room(conn, raw, fun) do
    case Rooms.normalize(raw) do
      {:ok, ^raw} -> fun.(raw)
      {:ok, room} -> redirect(conn, "/r/" <> room)
      :error -> redirect(conn, "/?error=room")
    end
  end

  defp nick(conn) do
    with enc when is_binary(enc) <- conn.cookies[@nick_cookie],
         {:ok, raw} <- Base.url_decode64(enc, padding: false),
         {:ok, nick} <- Rooms.valid_nick(raw) do
      nick
    else
      _ -> nil
    end
  end

  # Only same-site relative paths, so the form can't redirect elsewhere.
  defp safe_path("/" <> rest = path) when is_binary(rest) do
    if String.starts_with?(rest, ["/", "\\"]), do: "/", else: path
  end

  defp safe_path(_), do: "/"

  defp add_query(path, q) do
    [base | _] = String.split(path, "#", parts: 2)
    if String.contains?(base, "?"), do: base <> "&" <> q, else: base <> "?" <> q
  end

  defp https?(conn) do
    case get_req_header(conn, "x-forwarded-proto") do
      [proto | _] -> proto |> String.split(",") |> hd() |> String.trim() |> String.downcase() == "https"
      [] -> conn.scheme == :https
    end
  end

  defp redirect(conn, to) do
    conn |> put_resp_header("location", to) |> send_resp(303, "") |> halt()
  end

  defp html(conn, status, body) do
    conn
    |> put_resp_content_type("text/html")
    |> put_resp_header("x-content-type-options", "nosniff")
    |> put_resp_header("x-frame-options", "DENY")
    |> send_resp(status, body)
  end

  defp json(conn, status, data) do
    conn |> put_resp_content_type("application/json") |> send_resp(status, Jason.encode!(data))
  end
end
