// Package webhookapi:
//
//	hooks := webhookapi.New(webhookapi.Config{DB: db.DB, Jobs: jobs, Router: r, Auth: auth, Admin: admin})
//	err := hooks.Init() // before jobs.Init
//	err = hooks.Send(ctx, "order.new", order)
//
// Routes: /api/webhooks
package webhookapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
	jobapi "github.com/SORNISITH/job-api"
	"github.com/gin-gonic/gin"
)

const jobName = "webhook"

// Jobs [Interface]: queue that runs deliveries, *jobapi.Module fits.
type Jobs interface {
	Handle(name string, handler jobapi.Handler)
	Add(ctx context.Context, name string, data any) error
}

// Hook [Public]: one address that receives events.
type Hook struct {
	ID        string `json:"id" db:"id,key,size=40"`
	URL       string `json:"url" db:"url,size=500"`
	Events    string `json:"events" db:"events,size=500"`
	Secret    string `json:"-" db:"secret,size=80"`
	CreatedAt int64  `json:"created_at" db:"created_at"`
}

// Config [Public]: settings and dependencies.
type Config struct {
	DB         *sql.DB               // db.DB, required
	Jobs       Jobs                  // jobs, required
	Dialect    string                // "sqlite" (default) | "postgres" | "mysql"
	Router     gin.IRouter           // none (default) = no routes
	Auth       authapi.Authenticator // auth, required with Router
	Admin      gin.HandlerFunc       // perms.Require("webhooks", "manage"), required with Router
	Table      string                // "nz_webhooks" (default)
	Prefix     string                // "/api/webhooks" (default)
	Timeout    time.Duration         // 10 * time.Second (default)
	AllowLocal bool                  // true: http and private addresses, for development
	Logger     *slog.Logger          // slog.Default() (default)
}

// Module [Public]: sends events to other systems.
type Module struct {
	config Config
	table  dbtable.Table[Hook]
	client *http.Client
}

// delivery [Private]: one event for one hook, saved as job data.
type delivery struct {
	HookID string          `json:"hook"`
	ID     string          `json:"id"`
	Body   json.RawMessage `json:"body"`
}

// New [Public]: creates the module.
func New(config Config) *Module {
	if config.Dialect == "" {
		config.Dialect = "sqlite"
	}
	if config.Table == "" {
		config.Table = "nz_webhooks"
	}
	if config.Prefix == "" {
		config.Prefix = "/api/webhooks"
	}
	if config.Timeout <= 0 {
		config.Timeout = 10 * time.Second
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	dialer := &net.Dialer{Timeout: config.Timeout}
	if !config.AllowLocal {
		// Checks the resolved address, so a domain cannot point inside the network.
		dialer.Control = publicOnly
	}
	client := &http.Client{
		Timeout:       config.Timeout,
		Transport:     &http.Transport{DialContext: dialer.DialContext, ForceAttemptHTTP2: true, IdleConnTimeout: time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Module{config, dbtable.Table[Hook]{DB: config.DB, Dialect: config.Dialect, Name: config.Table}, client}
}

// Init [Public]: creates the table, sets the job and mounts the routes.
func (m *Module) Init() error {
	if m.config.DB == nil || m.config.Jobs == nil {
		return errors.New("webhook-api: DB and Jobs are required")
	}
	if m.config.Router != nil && (m.config.Auth == nil || m.config.Admin == nil) {
		return errors.New("webhook-api: Auth and Admin are required with Router")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := m.table.Sync(ctx); err != nil {
		return fmt.Errorf("webhook-api: %w", err)
	}
	m.config.Jobs.Handle(jobName, m.deliver)
	if m.config.Router == nil {
		return nil
	}
	r := m.config.Router.Group(m.config.Prefix, m.config.Auth.RequireAuth(), m.config.Admin)
	r.GET("", m.handleList)
	r.POST("", m.handleAdd)
	r.DELETE("/:id", m.handleDelete)
	r.POST("/:id/test", m.handleTest)
	return nil
}

// Add [Public]: saves a hook, the returned Secret checks its requests.
func (m *Module) Add(ctx context.Context, address string, events ...string) (Hook, error) {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.User != nil || len(address) > 500 ||
		(u.Scheme != "https" && !(m.config.AllowLocal && u.Scheme == "http")) {
		return Hook{}, errors.New("webhook-api: url must be an https address")
	}
	list := strings.Join(events, ",")
	if len(events) == 0 || len(list) > 500 || slices.ContainsFunc(events, func(e string) bool {
		return e == "" || strings.Contains(e, ",")
	}) {
		return Hook{}, errors.New("webhook-api: wrong events")
	}
	key := make([]byte, 32)
	rand.Read(key)
	hook := Hook{ID: rand.Text(), URL: address, Events: list, Secret: "whsec_" + base64.StdEncoding.EncodeToString(key), CreatedAt: time.Now().UnixMilli()}
	if err := m.table.Insert(ctx, hook); err != nil {
		return Hook{}, fmt.Errorf("webhook-api: %w", err)
	}
	return hook, nil
}

// List [Public]: all hooks.
func (m *Module) List(ctx context.Context) ([]Hook, error) {
	return m.table.Find(ctx, "ORDER BY created_at")
}

// Delete [Public]: removes a hook, its waiting deliveries are dropped.
func (m *Module) Delete(ctx context.Context, id string) error {
	_, err := m.table.Exec(ctx, "DELETE FROM {t} WHERE id = ?", id)
	return err
}

// Send [Public]: queues an event for every hook that wants it, "*" wants all.
func (m *Module) Send(ctx context.Context, event string, data any) error {
	hooks, err := m.List(ctx)
	if err != nil {
		return fmt.Errorf("webhook-api: %w", err)
	}
	var failed []error
	for _, hook := range hooks {
		events := strings.Split(hook.Events, ",")
		if slices.Contains(events, event) || slices.Contains(events, "*") {
			failed = append(failed, m.queue(ctx, hook.ID, event, data))
		}
	}
	return errors.Join(failed...)
}

// Sign [Public]: the Webhook-Signature value of a request.
func Sign(secret, id, timestamp string, body []byte) (string, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return "", fmt.Errorf("webhook-api: wrong secret: %w", err)
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%s.%s", id, timestamp, body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// Verify [Public]: checks a received request, refuses one older than 5 minutes.
func Verify(secret string, header http.Header, body []byte) bool {
	id, timestamp := header.Get("Webhook-Id"), header.Get("Webhook-Timestamp")
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || time.Since(time.Unix(seconds, 0)).Abs() > 5*time.Minute {
		return false
	}
	want, err := Sign(secret, id, timestamp, body)
	return err == nil && hmac.Equal([]byte(want), []byte(header.Get("Webhook-Signature")))
}

// queue [Private]: adds one delivery job.
func (m *Module) queue(ctx context.Context, hookID, event string, data any) error {
	body, err := json.Marshal(map[string]any{"type": event, "timestamp": time.Now().UTC().Format(time.RFC3339), "data": data})
	if err != nil {
		return fmt.Errorf("webhook-api: %w", err)
	}
	return m.config.Jobs.Add(ctx, jobName, delivery{hookID, rand.Text(), body})
}

// deliver [Private]: posts one event, an error makes the queue try again.
func (m *Module) deliver(ctx context.Context, data []byte) error {
	var d delivery
	if err := json.Unmarshal(data, &d); err != nil {
		return err
	}
	hooks, err := m.table.Find(ctx, "WHERE id = ?", d.HookID)
	if err != nil || len(hooks) == 0 {
		return err
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature, err := Sign(hooks[0].Secret, d.ID, timestamp, d.Body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hooks[0].URL, bytes.NewReader(d.Body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Webhook-Id", d.ID)
	req.Header.Set("Webhook-Timestamp", timestamp)
	req.Header.Set("Webhook-Signature", signature)
	res, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("webhook-api: receiver answered %d", res.StatusCode)
	}
	return nil
}

// publicOnly [Private]: refuses connections to local and private addresses.
func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := ap.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
		return errors.New("webhook-api: private address refused")
	}
	return nil
}

// handleList [Route]: GET /api/webhooks
func (m *Module) handleList(c *gin.Context) {
	hooks, err := m.List(c.Request.Context())
	if err != nil {
		m.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, hooks)
}

// handleAdd [Route]: POST /api/webhooks
func (m *Module) handleAdd(c *gin.Context) {
	var in struct {
		URL    string   `json:"url"`
		Events []string `json:"events"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "url and events are required"})
		return
	}
	hook, err := m.Add(c.Request.Context(), in.URL, in.Events...)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "use an https url and at least one event"})
		m.config.Logger.Warn("webhook-api", "error", err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"hook": hook, "secret": hook.Secret})
}

// handleDelete [Route]: DELETE /api/webhooks/:id
func (m *Module) handleDelete(c *gin.Context) {
	if err := m.Delete(c.Request.Context(), c.Param("id")); err != nil {
		m.fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// handleTest [Route]: POST /api/webhooks/:id/test
func (m *Module) handleTest(c *gin.Context) {
	hooks, err := m.table.Find(c.Request.Context(), "WHERE id = ?", c.Param("id"))
	if err == nil && len(hooks) == 0 {
		c.Status(http.StatusNotFound)
		return
	}
	if err == nil {
		err = m.queue(c.Request.Context(), hooks[0].ID, "ping", nil)
	}
	if err != nil {
		m.fail(c, err)
		return
	}
	c.Status(http.StatusAccepted)
}

// fail [Private]: logs the error and answers 500.
func (m *Module) fail(c *gin.Context, err error) {
	m.config.Logger.Error("webhook-api", "error", err)
	c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
}
