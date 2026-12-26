# ggscale-go

Go client for the [GG Scale](https://github.com/automoto/gg-scale) multiplayer game backend. Its only runtime dependency is [`coder/websocket`](https://github.com/coder/websocket).

- [Go SDK guide](https://docs.ggscale.com/wiki/Go-SDK/): sign-in, realtime events, retries, errors and relay moves
- [Wiki](https://docs.ggscale.com/wiki/): how each feature works, with its limits and errors
- [API reference](https://docs.ggscale.com/api/): every HTTP route
- [Go package reference](https://pkg.go.dev/github.com/automoto/ggscale-go): every type and method

## Install

```sh
go get github.com/automoto/ggscale-go
```

You need Go 1.26.12 or later.

## Quickstart

You need a server and a publishable key. The [server quickstart](https://docs.ggscale.com/wiki/Quickstart/) shows how to get both.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	ggscale "github.com/automoto/ggscale-go"
)

func main() {
	apiKey := os.Getenv("GGSCALE_API_KEY")
	c, err := ggscale.NewClient(ggscale.Options{
		BaseURL: "http://localhost:8080",
		APIKey:  apiKey,
	})
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	auth := ggscale.NewAnonymousAuth(c.Transport(), apiKey, "session.json")
	if err := c.Login(ctx, auth); err != nil {
		log.Fatal(err)
	}

	profile, err := c.Profile.Get(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%+v\n", profile)
}
```

[`examples/`](examples/) has more programs.

## API keys

Put only the **publishable key** in a game build. The **secret key** is for a game server or backend. `Client.Server` needs the secret key and gets a 403 with a publishable key. See [Core concepts](https://docs.ggscale.com/wiki/Core-Concepts/#api-key).

## Services

Each service is a field of `Client`. A `Client` is safe for concurrent use.

| Service | Use it for | Guide |
|---|---|---|
| `Auth` | Sign-up, email codes, passwords, Steam links, player deletion | [Authentication](https://docs.ggscale.com/wiki/Authentication-and-Players/), [Data deletion](https://docs.ggscale.com/wiki/Player-Data-Deletion/) |
| `Profile`, `Players` | Own profile, other players | [Player profiles](https://docs.ggscale.com/wiki/Player-Profiles/) |
| `Friends`, `Presence`, `Account` | Friend lists, blocks, online status, connect addresses | [Friends and presence](https://docs.ggscale.com/wiki/Friends-and-Presence/) |
| `Storage` | Saves and settings for each player | [Cloud saves](https://docs.ggscale.com/wiki/Cloud-Saves/) |
| `Leaderboards` | Scores, ranks, reset periods | [Leaderboards](https://docs.ggscale.com/wiki/Leaderboards/) |
| `Matchmaker` | Match tickets | [Matchmaking](https://docs.ggscale.com/wiki/Matchmaking/) |
| `Parties` | Groups that queue together | [Parties](https://docs.ggscale.com/wiki/Parties/) |
| `GameSessions`, `Invites`, `Signals` | P2P sessions, join codes, invites, WebRTC signals | [Game sessions and invites](https://docs.ggscale.com/wiki/Game-Sessions-and-Invites/) |
| `Relay` | TURN credentials | [P2P and TURN relay](https://docs.ggscale.com/wiki/P2P-Connectivity-and-TURN-Relay/) |
| `Realtime` | One-time WebSocket tickets | [Realtime events](https://docs.ggscale.com/wiki/Realtime-WebSocket-Events/) |
| `Fleets` | Lists of dedicated servers (beta) | [Server browser](https://docs.ggscale.com/wiki/Server-Browser/) |
| `Config` | Remote config | [Remote config](https://docs.ggscale.com/wiki/Remote-Config/) |
| `Server` | Calls from a game server or backend | [Server-tier API](https://docs.ggscale.com/wiki/Server-Tier-API/) |
| `Health` | Server status | [API reference](https://docs.ggscale.com/api/) |

## Development

```sh
make check             # lint, vet and unit tests
make test-integration  # tests against a real server (needs Docker)
make openapi-check     # check that each API operation has a method
```

The server repository owns the API contract, [`openapi.yaml`](https://github.com/automoto/gg-scale/blob/main/openapi.yaml). `make openapi-check` downloads it for the server version in `SPEC_REF`. To use a local file, set `SPEC=<path>`. The check skips the management and operator routes, because games do not call them.

`make test-integration` starts Postgres, the server and two relays, and removes them after the tests. Set `KEEP_STACK=1` to keep them.

## License

Apache 2.0. See [LICENSE](LICENSE).
