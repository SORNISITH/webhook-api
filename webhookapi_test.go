package webhookapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authapi "github.com/SORNISITH/auth-api"
	jobapi "github.com/SORNISITH/job-api"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

type fakeJobs struct {
	handler jobapi.Handler
	data    [][]byte
}

func (f *fakeJobs) Handle(_ string, h jobapi.Handler) { f.handler = h }

func (f *fakeJobs) Add(_ context.Context, _ string, data any) error {
	b, err := json.Marshal(data)
	f.data = append(f.data, b)
	return err
}

type fakeAuth struct{}

func (fakeAuth) CurrentUser(c *gin.Context) (authapi.User, bool) {
	id := c.GetHeader("X-User")
	return authapi.User{ID: id}, id != ""
}

func (fakeAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }

func (f fakeAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := f.CurrentUser(c); !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
}

func setup(t *testing.T, config Config) (*Module, *fakeJobs) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	jobs := &fakeJobs{}
	config.DB, config.Jobs = db, jobs
	m := New(config)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	return m, jobs
}

func TestSend(t *testing.T) {
	var header http.Header
	var body []byte
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header, body = r.Header, nil
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
	}))
	defer server.Close()
	m, jobs := setup(t, Config{AllowLocal: true})
	ctx := context.Background()
	hook, err := m.Add(ctx, server.URL, "order.new")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Send(ctx, "other", 1); err != nil || len(jobs.data) != 0 {
		t.Fatal("unwanted event was queued", err)
	}
	if err := m.Send(ctx, "order.new", map[string]int{"id": 7}); err != nil || len(jobs.data) != 1 {
		t.Fatal("event was not queued", err)
	}
	if err := jobs.handler(ctx, jobs.data[0]); err != nil {
		t.Fatal(err)
	}
	if !Verify(hook.Secret, header, body) || Verify(hook.Secret, header, append(body, ' ')) {
		t.Fatal("wrong signature check")
	}
	status = http.StatusInternalServerError
	if jobs.handler(ctx, jobs.data[0]) == nil {
		t.Fatal("a failed delivery must return an error")
	}
	if err := m.Delete(ctx, hook.ID); err != nil {
		t.Fatal(err)
	}
	if err := jobs.handler(ctx, jobs.data[0]); err != nil {
		t.Fatal("deleted hook must drop the job", err)
	}
}

func TestSafety(t *testing.T) {
	r := gin.New()
	m, _ := setup(t, Config{Router: r, Auth: fakeAuth{}, Admin: func(c *gin.Context) {
		if c.GetHeader("X-User") != "admin" {
			c.AbortWithStatus(http.StatusForbidden)
		}
	}})
	for user, want := range map[string]int{"": 401, "bob": 403, "admin": 200} {
		req := httptest.NewRequest("GET", "/api/webhooks", strings.NewReader(""))
		req.Header.Set("X-User", user)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatal(user, w.Code)
		}
	}
	if _, err := m.Add(context.Background(), "http://example.com", "a"); err == nil {
		t.Fatal("http was accepted")
	}
	for _, address := range []string{"127.0.0.1:443", "10.0.0.1:443", "169.254.169.254:80", "[::1]:443", "[::ffff:192.168.1.1]:443"} {
		if publicOnly("tcp", address, nil) == nil {
			t.Fatal("accepted", address)
		}
	}
}
