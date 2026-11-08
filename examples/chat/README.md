# Globex Chat (Elixir)

A real-time chat for the Globex workspace. There are no accounts: pick a nickname (stored in a cookie),
then join or create a room. Messages are pushed to everyone in the room over WebSockets, and each room
shows how many people are online. Built on Plug + Bandit + WebSockAdapter.

History is kept in memory: an ETS table holds the last 100 messages per room. Writes go through a
GenServer, which also tracks (and monitors) the connections in each room. History is lost on restart,
and a few sample messages are added at boot. Without JavaScript the page still works: the form posts
normally and you refresh to see new messages.

## Pages and endpoints

| Path | What |
|---|---|
| `GET /` | Rooms with online counts and the last message; join or create a room; set your nickname |
| `GET /join?room=name` | Redirects to `/r/name` (room names: 1-30 of `a-z 0-9 -`) |
| `POST /nick` | Sets your nickname (`nick`, plus `return_to`) |
| `GET /r/:room` | The room: history, composer, online count; JS upgrades it to live |
| `POST /r/:room/messages` | Posts a message without JS (`body`, up to 500 characters) and redirects back |
| `GET /r/:room/ws` | WebSocket (needs the nickname cookie). The server sends `history`, `message` and `presence`; the client sends `{"type":"message","body":…}` and `{"type":"ping"}` |
| `GET /api/rooms` | JSON list of rooms |
| `GET /api/rooms/:room/messages` | JSON history |
| `GET /healthz` | `{"ok":true,"checks":{"rooms":"ok"}}` (no external dependencies) |

## Environment

| Variable | Required | Notes |
|---|---|---|
| `PORT` | no | Default 8080, read in `config/runtime.exs` |

No database, no volume. It's a single instance: history and presence live in one BEAM node.

## Build and start

Railpack detects Elixir (1.18 from `mix.exs`) and runs `mix release`. It starts with
`/app/_build/prod/rel/chat/bin/chat start`. `mix.lock` is committed.
