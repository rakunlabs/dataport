package server

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rakunlabs/ada"
	mfolder "github.com/rakunlabs/ada/handler/folder"
	mlog "github.com/rakunlabs/ada/middleware/log"
	mrecover "github.com/rakunlabs/ada/middleware/recover"
	mrequestid "github.com/rakunlabs/ada/middleware/requestid"
	mserver "github.com/rakunlabs/ada/middleware/server"
	mtelemetry "github.com/rakunlabs/ada/middleware/telemetry"

	"github.com/rakunlabs/hardloop"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/cluster"
	"github.com/rakunlabs/dataport/internal/config"
	"github.com/rakunlabs/dataport/internal/crypto"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/sso"
	"github.com/rakunlabs/dataport/internal/store"
)

//go:embed all:dist
var uiFS embed.FS

const cookieName = "dataport_session"

type Server struct {
	cfg    *config.Config
	store  *store.Store
	auth   *auth.Auth
	cipher *crypto.Cipher
	engine Engine
	// router is set when the replicas form a cluster.
	router *cluster.Router
	local  *engine.Manager
	sso    *sso.Manager
	mux    *ada.Server
	// Bound scheduled work per instance, including the startup catch-up.
	docDispatch        sync.Mutex
	docJobsMu          sync.Mutex
	docJobs            *hardloop.CronJob
	docJobsSpec        string
	docScheduleChanged chan struct{}
	docRunMu           sync.Mutex
	docRun             docRun
	docRunAverage      int64
	// docExport is held while documentation is pushed to a search service.
	docExport    sync.Mutex
	docExportMu  sync.Mutex
	docExportRun docExportStatus
	// docExportSave keeps two changes of the push settings, from the admin
	// UI or MCP, from writing over each other.
	docExportSave   sync.Mutex
	notebookMu      sync.Mutex
	notebookRunning int
	notebookContext context.Context
	notebookStop    context.CancelFunc
	notebookWorkers sync.WaitGroup
	// stopping is set, under notebookMu, once shutdown waits for the
	// workers: none may start after that.
	stopping bool
	// base is the configuration as loaded; cfg holds it with the settings
	// admins saved over it. settingsMu guards cfg.Query, cfg.MCP,
	// cfg.Notebook, cfg.Connections and cfg.Docs, which change while running.
	base       config.Config
	settingsMu sync.RWMutex
	// external is the public address in use, guarded by settingsMu.
	external string
	// tag is the short id of this store's instance, guarded by settingsMu.
	tag string
}

// New builds the server. rt, when not nil, is the cluster the engine's work
// is routed through.
func New(cfg *config.Config, st *store.Store, au *auth.Auth, ci *crypto.Cipher, en *engine.Manager, sm *sso.Manager, rt ...*cluster.Router) (*Server, error) {
	s := &Server{cfg: cfg, base: *cfg, store: st, auth: au, cipher: ci, engine: en, local: en, sso: sm, docScheduleChanged: make(chan struct{}, 1)}
	if len(rt) > 0 && rt[0] != nil {
		s.engine, s.router = rt[0], rt[0]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := s.loadSettings(ctx, true); err != nil {
		return nil, fmt.Errorf("load server settings; %w", err)
	}

	if err := s.loadExternalURL(ctx); err != nil {
		return nil, fmt.Errorf("load external URL; %w", err)
	}

	s.notebookContext, s.notebookStop = context.WithCancel(context.Background())

	index, _ := fs.ReadFile(uiFS, "dist/index.html")

	mux := ada.New()
	mux.Use(
		mrecover.Middleware(),
		mserver.Middleware(config.Service),
		mrequestid.Middleware(),
		mlog.Middleware(),
		mtelemetry.Middleware(),
		securityHeaders(contentPolicy(index)),
	)

	base := mux.Group(cfg.Server.BasePath)

	base.GET("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("OK"))
	})

	api := base.Group("/api/v1", limitBody(4<<20), sameOrigin)

	api.GET("/auth/info", s.authInfo)
	api.POST("/auth/login", s.login)
	api.POST("/auth/logout", s.logout)

	// The provider redirects the browser here, so this route is outside the
	// same-origin check; ada's strategy validates state, nonce and PKCE.
	base.GET("/api/v1/auth/sso/{name}", s.ssoLogin)
	base.GET("/api/v1/auth/sso/callback/{name}", s.ssoLogin)

	user := api.Group("", s.requireUser)
	user.GET("/me", s.me)
	user.GET("/about", s.about)
	user.POST("/me/password", s.changePassword)
	user.GET("/connections", s.listMyConnections)
	user.GET("/my-connections", s.listPersonalConnections)
	user.POST("/my-connections", s.createPersonalConnection)
	user.POST("/my-connections/test", s.testPersonalConnection)
	user.PUT("/my-connections/{id}", s.updatePersonalConnection)
	user.DELETE("/my-connections/{id}", s.deletePersonalConnection)
	user.GET("/my-connections/clone/{id}", s.cloneConnection)
	user.GET("/my-connections/drivers", s.personalDrivers)
	user.GET("/connections/{id}/schemas", s.schemas)
	user.GET("/connections/{id}/objects", s.objects)
	user.GET("/connections/{id}/columns", s.columns)
	user.GET("/connections/{id}/resolve-table", s.resolveTable)
	user.GET("/connections/{id}/structure", s.structure)
	user.GET("/connections/{id}/routines", s.routines)
	user.GET("/connections/{id}/definition", s.definition)
	user.GET("/connections/{id}/diagram", s.diagram)
	// Admins may turn documentation off for everyone.
	docs := s.requireDocs
	user.GET("/connections/{id}/docs", docs(s.serveDoc))
	user.POST("/connections/{id}/docs/refresh", docs(s.serveDoc))
	user.GET("/docs", docs(s.listDocs))
	user.PUT("/connections/{id}/credentials", s.setCredential)
	user.DELETE("/connections/{id}/credentials", s.deleteCredential)
	user.POST("/connections/{id}/query", s.runQuery)
	user.POST("/connections/{id}/explain", s.explainQuery)
	user.POST("/connections/{id}/count", s.countQuery)
	user.POST("/connections/{id}/disconnect", s.disconnect)
	user.PUT("/connections/{id}/read-only", s.setSelfReadOnly)
	user.GET("/connections/{id}/processes", s.processes)
	user.POST("/connections/{id}/processes/kill", s.killProcess)
	user.GET("/connections/{id}/users", s.dbUsers)
	user.GET("/connections/{id}/grants", s.dbGrants)
	user.GET("/connections/{id}/export", s.export)
	user.POST("/connections/{id}/export-query", s.checkExportQuery)
	user.GET("/connections/{id}/export-query", s.exportQuery)
	user.POST("/connections/{id}/import", s.importRows)
	user.POST("/connections/{id}/transfer", s.transfer)
	user.POST("/connections/{id}/generate", s.generate)
	user.POST("/connections/{id}/generate/preview", s.generatePreview)
	user.POST("/connections/{id}/edits", s.applyEdits)
	user.POST("/connections/{id}/edits/preview", s.previewEdits)
	user.GET("/connections/{id}/vector/collections", s.vectorCollections)
	// The collection goes in the query: names may hold a slash, as
	// Pinecone's index/namespace.
	user.GET("/connections/{id}/vector/collection", s.vectorCollection)
	user.POST("/connections/{id}/vector/scroll", s.vectorScroll)
	user.POST("/connections/{id}/vector/search", s.vectorSearch)
	user.POST("/connections/{id}/vector/count", s.vectorCount)
	user.POST("/connections/{id}/vector/upsert", s.vectorUpsert)
	user.POST("/connections/{id}/vector/delete", s.vectorDelete)
	user.GET("/connections/{id}/document/collections", s.documentCollections)
	user.GET("/connections/{id}/document/collection", s.documentCollection)
	user.POST("/connections/{id}/document/find", s.documentFind)
	user.POST("/connections/{id}/document/count", s.documentCount)
	user.POST("/connections/{id}/document/aggregate", s.documentAggregate)
	user.POST("/connections/{id}/document/insert", s.documentInsert)
	user.POST("/connections/{id}/document/update", s.documentUpdate)
	user.POST("/connections/{id}/document/delete", s.documentDelete)
	user.POST("/connections/{id}/document/statement", s.documentStatement)
	user.GET("/connections/{id}/kv/databases", s.kvDatabases)
	user.POST("/connections/{id}/kv/scan", s.kvScan)
	user.POST("/connections/{id}/kv/get", s.kvGet)
	user.POST("/connections/{id}/kv/set", s.kvSet)
	user.POST("/connections/{id}/kv/expire", s.kvExpire)
	user.POST("/connections/{id}/kv/delete", s.kvDelete)
	user.POST("/connections/{id}/kv/command", s.kvCommand)
	user.GET("/queries", s.listRuns)
	user.POST("/queries/{queryID}/cancel", s.cancelQuery)
	user.POST("/connections/{id}/tx", s.endTx)
	user.GET("/tx", s.listTxs)
	user.GET("/mcp/access", s.getMCPAccess)
	user.PUT("/mcp/access", s.setMCPAccess)
	user.GET("/tokens", s.listTokens)
	user.POST("/tokens", s.createToken)
	user.DELETE("/tokens/{id}", s.deleteToken)
	user.GET("/ai", s.aiInfo)
	user.POST("/ai/chat", s.aiChat)
	user.POST("/ai/complete", s.aiInlineComplete)
	user.GET("/ai/conversations", s.listAIConversations)
	user.DELETE("/ai/conversations", s.deleteAIConversations)
	user.GET("/ai/conversations/{conv}", s.getAIConversation)
	user.PUT("/ai/conversations/{conv}", s.renameAIConversation)
	user.DELETE("/ai/conversations/{conv}", s.deleteAIConversation)
	user.GET("/history", s.myHistory)
	user.GET("/saved", s.listSaved)
	user.POST("/saved", s.createSaved)
	user.PUT("/saved/{id}", s.updateSaved)
	user.DELETE("/saved/{id}", s.deleteSaved)
	// Admins choose which groups may use notebooks at all.
	nb := s.requireNotebooks
	user.GET("/notebooks", nb(s.listNotebooks))
	user.POST("/notebooks", nb(s.saveNotebook))
	user.GET("/notebooks/{note}", nb(s.getNotebook))
	user.PUT("/notebooks/{note}", nb(s.saveNotebook))
	user.DELETE("/notebooks/{note}", nb(s.deleteNotebook))
	user.POST("/notebooks/{note}/publish", nb(s.publishNotebook))
	user.GET("/notebooks/{note}/access", nb(s.notebookSharing))
	user.PUT("/notebooks/{note}/access", nb(s.notebookSharing))
	user.GET("/notebooks/{note}/subjects", nb(s.notebookSubjects))
	user.POST("/notebooks/{note}/run", nb(s.runNotebook))
	user.GET("/notebooks/{note}/runs", nb(s.notebookRuns))
	user.GET("/notebooks/{note}/runs/{run}", nb(s.notebookRunAction))
	user.POST("/notebooks/{note}/runs/{run}/cancel", nb(s.notebookRunAction))
	user.GET("/notebooks/{note}/state", nb(s.notebookStateAction))
	user.PUT("/notebooks/{note}/state", nb(s.notebookStateAction))
	user.GET("/notebooks/{note}/question", nb(s.notebookQuestion))
	user.POST("/notebooks/{note}/runs/{run}/answer", nb(s.answerNotebookQuestion))
	user.GET("/notebook-runs", nb(s.allNotebookRuns))
	user.GET("/notebook-schedules", nb(s.listNotebookSchedules))
	user.POST("/notebook-schedules", nb(s.saveNotebookSchedule))
	user.GET("/notebook-schedules/next", nb(s.nextScheduleRuns))
	user.POST("/notebook-schedules/test-mail", nb(s.testScheduleMail))
	user.PUT("/notebook-schedules/{schedule}", nb(s.saveNotebookSchedule))
	user.DELETE("/notebook-schedules/{schedule}", nb(s.deleteNotebookSchedule))
	user.POST("/notebook-schedules/{schedule}/run", nb(s.runNotebookScheduleNow))
	api.GET("/run/{path}", s.publishedNotebook)
	api.POST("/run/{path}", s.publishedNotebook)
	api.GET("/run/{path}/{cell}", s.publishedNotebook)
	api.POST("/run/{path}/{cell}", s.publishedNotebook)
	// QUERY (RFC draft "safe method with body") sends the input as JSON in
	// the body like POST but is read-only like GET.
	api.HandleWithMethod(methodQuery, "/run/{path}", s.publishedNotebook)
	api.HandleWithMethod(methodQuery, "/run/{path}/{cell}", s.publishedNotebook)

	admin := api.Group("/admin", s.requireUser, s.requireAdmin)
	admin.GET("/drivers", s.drivers)
	admin.GET("/pool-defaults", s.poolDefaults)
	admin.GET("/users", s.listUsers)
	admin.POST("/users", s.createUser)
	admin.PUT("/users/{id}", s.updateUser)
	admin.DELETE("/users/{id}", s.deleteUser)
	admin.GET("/groups", s.listGroups)
	admin.POST("/groups", s.createGroup)
	admin.PUT("/groups/{id}", s.updateGroup)
	admin.DELETE("/groups/{id}", s.deleteGroup)
	admin.GET("/connections", s.adminListConnections)
	admin.POST("/connections", s.adminCreateConnection)
	admin.POST("/connections/test", s.adminTestConnection)
	admin.GET("/connections/{id}", s.adminGetConnection)
	admin.PUT("/connections/{id}", s.adminUpdateConnection)
	admin.DELETE("/connections/{id}", s.adminDeleteConnection)
	admin.GET("/logs", s.adminLogs)
	admin.GET("/cluster", s.adminCluster)
	admin.POST("/cluster/release", s.adminReleasePool)
	admin.GET("/settings", s.adminGetSettings)
	admin.PUT("/settings", s.adminSetSettings)
	admin.GET("/sessions/lifetime", s.adminGetSessionLifetime)
	admin.PUT("/sessions/lifetime", s.adminSetSessionLifetime)
	admin.GET("/ai", s.adminGetAI)
	admin.PUT("/ai", s.adminSetAI)
	admin.POST("/ai/test", s.adminTestAI)
	admin.GET("/ai/completion", s.adminGetAIComplete)
	admin.PUT("/ai/completion", s.adminSetAIComplete)
	admin.POST("/ai/completion/test", s.adminTestAIComplete)
	admin.GET("/secret-key", s.adminGetSecretKey)
	admin.POST("/secret-key/rotate", s.adminRotateSecretKey)
	admin.GET("/external-url", s.adminGetExternalURL)
	admin.PUT("/external-url", s.adminSetExternalURL)
	admin.GET("/login-page", s.adminGetLoginPage)
	admin.PUT("/login-page", s.adminSetLoginPage)
	admin.GET("/notifications", s.adminGetNotifications)
	admin.PUT("/notifications", s.adminSetNotifications)
	admin.POST("/notifications/test", s.adminTestNotifications)
	admin.GET("/notebook-access", s.adminGetNotebookAccess)
	admin.PUT("/notebook-access", s.adminSetNotebookAccess)
	admin.GET("/doc-access", s.adminGetFeatureAccess(docAccessSetting))
	admin.PUT("/doc-access", s.adminSetFeatureAccess(docAccessSetting))
	admin.GET("/docs/schedule", s.adminGetDocSchedule)
	admin.PUT("/docs/schedule", s.adminSetDocSchedule)
	admin.POST("/docs/run", docs(s.adminRunDocs))
	admin.GET("/docs/export", s.adminGetDocExport)
	admin.PUT("/docs/export", s.adminSetDocExport)
	admin.POST("/docs/export/run", docs(s.adminRunDocExport))
	admin.GET("/docs/connections", s.adminListDocConnections)
	admin.PUT("/docs/connections/{id}", s.adminSetDocConnection)
	admin.GET("/docs/connections/{id}/schemas", s.adminDocConnectionSchemas)
	admin.POST("/docs/connections/{id}/run", docs(s.adminRunDocConnection))
	admin.GET("/oauth/clients", s.adminListOAuthClients)
	admin.DELETE("/oauth/clients/{id}", s.adminDeleteOAuthClient)
	admin.GET("/sso", s.adminListSSO)
	admin.POST("/sso", s.adminSaveSSO)
	admin.PUT("/sso/{name}", s.adminSaveSSO)
	admin.DELETE("/sso/{name}", s.adminDeleteSSO)
	admin.DELETE("/users/{id}/identities", s.adminUnlinkSSO)

	s.mux = mux

	if cfg.MCP.Enabled {
		h := s.mcpHandler()
		base.Handle("/mcp", h)
		// One endpoint per connection, for clients set up for one database.
		base.Handle("/mcp/{conn}", h)
		// Download links of dataport_export; each is its own credential.
		base.GET(mcpExportPath+"{key}", s.mcpDownload)

		s.registerOAuth()

		user.GET("/oauth/authorize", s.oauthAuthorizeInfo)
		user.POST("/oauth/authorize", s.oauthApprove)
	}

	sub, err := fs.Sub(uiFS, "dist")
	if err != nil {
		return nil, err
	}

	folder, err := mfolder.New(&mfolder.Config{
		BasePath:       cfg.Server.BasePath,
		PrefixPath:     cfg.Server.BasePath,
		Index:          true,
		StripIndexName: true,
		SPA:            true,
		CacheRegex: []*mfolder.RegexCacheStore{
			{Regex: `^index\.html$`, CacheControl: "no-store"},
		},
	})
	if err != nil {
		return nil, err
	}

	folder.SetFs(http.FS(sub))
	base.Handle("/*", folder)

	if cfg.Server.BasePath != "" {
		target := cfg.Server.BasePath + "/"
		base.Handle("", http.RedirectHandler(target, http.StatusMovedPermanently))
	}

	s.mux = mux

	return s, nil
}

// addWorker counts background work that shutdown waits for. It refuses
// once shutdown began: a WaitGroup may not grow while it is waited on.
func (s *Server) addWorker() bool {
	s.notebookMu.Lock()
	defer s.notebookMu.Unlock()

	if s.stopping {
		return false
	}

	s.notebookWorkers.Add(1)

	return true
}

// stopWorkers cancels background work and waits for it to end.
func (s *Server) stopWorkers() {
	s.notebookMu.Lock()
	s.stopping = true
	s.notebookMu.Unlock()

	s.notebookStop()
	s.notebookWorkers.Wait()
}

func (s *Server) Start(ctx context.Context) error {
	defer s.stopWorkers()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	maintenanceDone := make(chan struct{})
	go func() { defer close(maintenanceDone); s.maintainNotebookRuns(ctx) }()
	defer func() { cancel(); <-maintenanceDone }()
	docsDone := make(chan struct{})
	go func() { defer close(docsDone); s.runDocJobs(ctx) }()
	defer func() { cancel(); <-docsDone }()
	schedulesDone := make(chan struct{})
	go func() { defer close(schedulesDone); s.runNotebookSchedules(ctx) }()
	defer func() { cancel(); <-schedulesDone }()
	settingsDone := make(chan struct{})
	go func() { defer close(settingsDone); s.reloadSettings(ctx) }()
	defer func() { cancel(); <-settingsDone }()

	addr := net.JoinHostPort(s.cfg.Server.Host, s.cfg.Server.Port)
	slog.Info("starting server", "addr", addr, "base_path", s.cfg.Server.BasePath)

	return s.mux.StartWithContext(ctx, addr)
}

func (s *Server) isSecure(r *http.Request) bool {
	return s.cfg.Auth.SecureCookie || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// cookiePath is where the browser sends the session cookie: the path it
// sees, with a proxy's prefix or the external URL's path, as the SSO
// cookies use.
func (s *Server) cookiePath(r *http.Request) string {
	return s.publicPath(r) + "/"
}

// setCookie sets the cookie of a new session. A remembered session's cookie
// lasts its idle window and is renewed while used; any other lives until the
// browser closes.
func (s *Server) setCookie(w http.ResponseWriter, r *http.Request, token string, remember bool) {
	s.setCookieFor(w, r, token, s.auth.Lifetime().CookieMaxAge(remember))
}

// setCookieFor sets the session cookie for maxAge; zero ends it with the
// browser.
func (s *Server) setCookieFor(w http.ResponseWriter, r *http.Request, token string, maxAge time.Duration) {
	c := &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     s.cookiePath(r),
		HttpOnly: true,
		Secure:   s.isSecure(r),
		SameSite: http.SameSiteLaxMode,
	}

	if maxAge > 0 {
		c.MaxAge = max(1, int(maxAge.Seconds()))
	}

	http.SetCookie(w, c)
}

func (s *Server) clearCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     s.cookiePath(r),
		HttpOnly: true,
		Secure:   s.isSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}
