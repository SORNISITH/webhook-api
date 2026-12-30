// Demo of webhook-api: go run ./example, then open http://127.0.0.1:8083
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"html/template"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	jobapi "github.com/SORNISITH/job-api"
	themeui "github.com/SORNISITH/theme-ui"
	webhookapi "github.com/SORNISITH/webhook-api"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var pageText string

var page = template.Must(template.New("page").Parse(pageText))

// demoAuth [Private]: everyone is the user "demo", never use it in a real app.
type demoAuth struct{}

// CurrentUser [Private]: the demo user.
func (demoAuth) CurrentUser(*gin.Context) (authapi.User, bool) {
	return authapi.User{ID: "demo"}, true
}

// InjectUser [Private]: does nothing.
func (demoAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }

// RequireAuth [Private]: lets everyone pass.
func (demoAuth) RequireAuth() gin.HandlerFunc { return func(*gin.Context) {} }

// check [Private]: stops the demo on a setup error.
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	db, err := sql.Open("sqlite", ":memory:")
	check(err)
	db.SetMaxOpenConns(1)
	r := gin.Default()
	check(themeui.New(themeui.Config{Router: r, Pick: func(c *gin.Context) themeui.Theme {
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		return theme
	}}).Init())
	r.GET("/", func(c *gin.Context) {
		if name, set := c.GetQuery("theme"); set {
			if theme, ok := themeui.Find(name); ok {
				c.SetCookie("theme", theme.Name, 0, "/", "", false, true)
			} else {
				c.SetCookie("theme", "", -1, "/", "", false, true)
			}
			c.Redirect(http.StatusSeeOther, "/")
			return
		}
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		c.Header("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(c.Writer, gin.H{"Themes": themeui.Themes, "Theme": theme}); err != nil {
			log.Print(err)
		}
	})
	var (
		mu     sync.Mutex
		lines  []string
		online = true
		secret string
	)
	say := func(line string) { lines = append(lines, time.Now().Format("15:04:05 ")+line) }
	jobs := jobapi.New(jobapi.Config{DB: db})
	hooks := webhookapi.New(webhookapi.Config{DB: db, Jobs: jobs, AllowLocal: true})
	check(hooks.Init())
	check(jobs.Init())
	hook, err := hooks.Add(context.Background(), "http://127.0.0.1:8083/receiver", "order.new")
	check(err)
	secret = hook.Secret
	// The other system: checks the signature and answers.
	r.POST("/receiver", func(c *gin.Context) {
		body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err != nil || !webhookapi.Verify(secret, c.Request.Header, body):
			say("refused: wrong signature")
			c.Status(http.StatusUnauthorized)
		case !online:
			say("receiver is offline, will be tried again")
			c.Status(http.StatusServiceUnavailable)
		default:
			say("received " + string(body))
		}
	})
	r.POST("/order", func(c *gin.Context) {
		if err := hooks.Send(c.Request.Context(), "order.new", gin.H{"total": "12.50"}); err != nil {
			c.Status(http.StatusInternalServerError)
		}
	})
	r.POST("/toggle", func(*gin.Context) {
		mu.Lock()
		defer mu.Unlock()
		online = !online
	})
	r.GET("/state", func(c *gin.Context) {
		mu.Lock()
		defer mu.Unlock()
		c.JSON(http.StatusOK, gin.H{"online": online, "lines": lines})
	})
	check(r.Run("127.0.0.1:8083"))
}
