# webhook-api: Tell other systems about new events

**[Example](https://sornisith.github.io/example/webhook-api)**

Sends signed events such as a new order or booking to other systems. Failed deliveries are tried again with `job-api`.

## Configuration

```go
jobs := jobapi.New(jobapi.Config{DB: db.DB, Dialect: string(db.Dialect)})
hooks := webhookapi.New(webhookapi.Config{
	DB: db.DB, Dialect: string(db.Dialect), Jobs: jobs,
	Router: r, Auth: auth, Admin: perms.Require("webhooks", "manage"),
})
err := hooks.Init() // before jobs.Init
err = jobs.Init()
err = hooks.Send(ctx, "order.new", order)
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `DB` | `*sql.DB` | required |
| `Jobs` | `webhookapi.Jobs` | required: `*jobapi.Module` |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `Router` | `gin.IRouter` | none = no routes |
| `Auth` | `authapi.Authenticator` | required with `Router` |
| `Admin` | `gin.HandlerFunc` | required with `Router` |
| `Table` | `string` | `"nz_webhooks"` |
| `Prefix` | `string` | `"/api/webhooks"` |
| `Timeout` | `time.Duration` | `10s` |
| `AllowLocal` | `bool` | `false`; `true` = http and private addresses, development only |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

```go
booking := bookingapi.Config{OnChange: func(ctx context.Context, b bookingapi.Booking) {
	if err := hooks.Send(ctx, "booking.changed", b); err != nil {
		slog.Error("webhook", "error", err)
	}
}}
```

## API

- `webhookapi.New(config Config) *Module`, `(m *Module) Init() error`
- `Add(ctx, url, events...) (Hook, error)`, `List(ctx) ([]Hook, error)`, `Delete(ctx, id) error`
- `Send(ctx, event, data) error`: `"*"` in a hook takes every event
- `webhookapi.Verify(secret, header, body) bool`, `Sign(secret, id, timestamp, body) (string, error)`

```go
body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
if err != nil || !webhookapi.Verify(secret, r.Header, body) {
	w.WriteHeader(http.StatusUnauthorized)
	return
}
```

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/webhooks` | hooks |
| `POST` | `/api/webhooks` `{"url": "https://example.com/hook", "events": ["order.new"]}` | `201` hook and secret, shown once |
| `DELETE` | `/api/webhooks/:id` | `204` |
| `POST` | `/api/webhooks/:id/test` | `202`, sends `ping` |

## Limits

- Retries follow `job-api`: 5 tries, waits 10s, 20s, 40s, 80s.
- An event can arrive twice: the receiver checks `Webhook-Id`.
- Redirects are not followed.
- Secrets are saved as plain text in the database.
- `data` is saved as plain JSON in the job table: no passwords.

## Example

```sh
go run ./example # http://127.0.0.1:8083
```

- A demo login lets everyone in: for your own computer only.
