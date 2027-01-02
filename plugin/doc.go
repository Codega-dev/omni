// Package plugin is the SDK for writing omni plugins: standalone
// Go programs that authenticate as a Users row of kind="plugin",
// register reverse-RPC handlers, subscribe to engine events over
// graphql-transport-ws, and call back through the GraphQL API.
//
// Minimal plugin shape:
//
//	func main() {
//	    secrets := plugin.ReadSecrets(plugin.SecretsPaths("my-plugin", "")...)
//	    creds, err := plugin.Connect("my-plugin",
//	        plugin.ConnectConfigFrom("", secrets, os.Args[1:]))
//	    if err != nil { log.Fatal(err) }
//
//	    p, err := plugin.New(creds)
//	    if err != nil { log.Fatal(err) }
//	    p.Name = "my"
//
//	    p.Handle("my.greet", func(ctx context.Context, body []byte) ([]byte, error) {
//	        // The server vouches for who is calling — read it from context, not body.
//	        id, _ := plugin.IdentityFromContext(ctx)
//	        return json.Marshal(map[string]string{"hello": id.Email})
//	    })
//
//	    p.OnEvent("ticketsEvents", nil, func(ctx context.Context, ev eventbus.Event) error {
//	        if p.Dedup.Seen(ev) { return nil }
//	        log.Printf("ticket %s changed", ev.ResourceID)
//	        return nil
//	    })
//
//	    log.Fatal(p.Run(ctx))
//	}
//
// A client then calls it with `POST /plugin/my.greet` (a JSON body), and the
// response is the bytes the handler returned. A plugin that cannot do its
// job still connects and registers with no handlers through RunUnconfigured,
// so the operator GUI can say why instead of watching a crash loop.
//
// **invariant:** the SDK is unprivileged. Plugins use the same
// GraphQL surface as any other client; the only thing that
// distinguishes them is kind="plugin" on their Users row. There is no
// backdoor.
//
// **invariant:** every transport (HTTP and WS) attaches the Bearer
// token from Credentials. An unset API key is rejected at New time,
// before any request goes out.
//
// **invariant:** Subscriber.Run reconnects on drop with exponential
// backoff between 1s and 30s, at the bottom again after a connection
// that held (HandlerConn.Run the same). The only way it returns is ctx
// cancellation or a programmer error (empty Field, nil handler).
// Network failures stay inside the reconnect loop.
//
// Idempotency is the plugin author's responsibility. The Deduper
// helper tracks the latest OccurredAt per resource so re-delivered
// events after a reconnect are short-circuited; plugins that
// side-effect (send email, charge card) must use it or build their
// own equivalent. The engine does not sequence-number events.
//
// The graphql-transport-ws client implementation in this package is
// a near-duplicate of gqlsource/websocket.go in the garnish module.
// Drift between them is the main maintenance risk.
package plugin
