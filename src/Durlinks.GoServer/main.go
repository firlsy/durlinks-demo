package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type ctxKey int

const claimsKey ctxKey = 1

// AppVersion is the release number: `durlinks-server --version` prints it and the admin
// console footer shows the same string. Bump it together with docs/VERSION.md.
const AppVersion = "1.9.1"

type App struct {
	db           *DB
	auth         *Auth
	captcha      *CaptchaStore
	loginGuard   *loginLimiter
	loginIPGuard *queryLimiter
	// captchaGuard counts captcha failures only, independent of the password failure counter:
	// a wrong captcha must not lock out the target account, but scripts must not be able to
	// try captchas without limit either.
	captchaGuard *queryLimiter
	// captchaGenGuard caps captcha generation per real IP: generation was
	// unlimited, so a script could mint captchas (and store entries)
	// without bound. The bucket stays per-IP (a User-Agent component would
	// be attacker-controlled — rotating the header would defeat the cap
	// entirely, while identical-UA fleets behind one NAT would still
	// collide), so NAT headroom comes from the quota instead: 90/min
	// covers dozens of users behind one egress IP loading/refreshing the
	// login page in the same minute, while a single IP still cannot fill
	// the bounded captcha store on its own within one TTL.
	captchaGenGuard *queryLimiter
	mfaGuard        *queryLimiter
	// stepUpGuard is the shared failure limiter for step-up password
	// checks (MFA setup/verify/disable, change password), keyed by
	// account + real IP. Separate instance from loginGuard so the two
	// budgets never consume each other. stepUpGuardMu only guards lazy
	// init for tests constructing App by hand.
	stepUpGuard   *loginLimiter
	stepUpGuardMu sync.Mutex
	// mfaChallenges holds in-flight second-step login challenges: opaque,
	// single-use, 5-minute tokens issued after the password step passed.
	// They are not JWTs and can never be used as session credentials.
	undoMu        sync.Mutex
	undoStore     *undoStore
	mfaMu         sync.Mutex
	mfaChallenges map[string]*mfaChallenge
	// mfaGen is the per-account challenge generation: every issue bumps it,
	// so a challenge taken out of the map (second step in flight) cannot
	// succeed or re-insert itself once a newer challenge exists.
	mfaGen map[int]uint64
	// llmProbeGuard caps LLM probe/model-list calls per real IP (P3-3):
	// 10 per minute. Probes can take 35s each and their bare
	// success/failure already distinguishes intranet port liveness.
	llmProbeGuard *queryLimiter
	submitGuard   *queryLimiter
	// shareBoxGuard caps share-code minting per real IP (收纳箱分享):
	// the endpoint is unauthenticated and writes a row per call.
	shareBoxGuard *queryLimiter
	// shareBoxDaily caps successful share mints per real IP per
	// Asia/Shanghai calendar day (limit configurable in 系统设置).
	shareBoxDaily *shareBoxDailyLimiter
	cfg           *Config
	baseDir       string
	webMode       string
	adminWebMode  string
	userSite      string
	adminSite     string
	publicPort    int
	adminPort     int
	// Link-check task queue (check_tasks.go): one serial worker per App.
	checkQueueMu      sync.Mutex
	checkQueueWake    chan struct{}
	checkQueueStop    chan struct{}
	checkQueueDone    chan struct{}
	checkQueueStarted bool
	checkQueueCtl     sync.Map // map[int]*checkTaskCtl, only for the running task
	// checkSubmitMu serialises submitCheckTask's dedup-check + insert, so two
	// concurrent clicks cannot both pass the "no active duplicate" check.
	checkSubmitMu sync.Mutex
	// Browser-source checks (check_browser.go): per-task failed ids reported
	// by the page, so completion can notify / AI-analyse like a server run.
	browserCheckState sync.Map // map[int]*browserCheckState
	// Weekly failed-links digest (digest.go): serializes the decide-build-mark
	// unit so two concurrent ticks cannot both claim the same fire time.
	digestMu sync.Mutex
	// Audit login-failure coalescing windows (audit.go): bounded map,
	// lazily initialized so hand-built test Apps work without setup.
	auditFailMu      sync.Mutex
	auditFailWindows map[string]*auditFailEntry
}

func (a *App) logf(format string, args ...any) { log.Printf(format, args...) }

// writeInternalErr handles 500s uniformly: the real error goes only to the server log,
// while clients get a fixed message, preventing leaks of database engine names, table
// names, connection addresses, file paths and other internal details.
func writeInternalErr(w http.ResponseWriter, err error) {
	log.Printf("[internal] %v", err)
	writeErr(w, http.StatusInternalServerError, "服务器内部错误")
}

// cookieSecure decides whether the auth cookie should carry the Secure flag.
// True on direct TLS or explicit CookieSecure config; behind a proxy, X-Forwarded-Proto is trusted.
func (a *App) cookieSecure(r *http.Request) bool {
	if a.cfg != nil && a.cfg.Security.CookieSecure {
		return true
	}
	if r.TLS != nil {
		return true
	}
	if a.cfg != nil && a.cfg.Security.BehindProxy && a.trustedProxy(r) {
		return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
	}
	return false
}

func claimsFrom(r *http.Request) *JWTClaims {
	if v, ok := r.Context().Value(claimsKey).(*JWTClaims); ok {
		return v
	}
	return nil
}

func main() {
	var (
		configPath  = flag.String("config", "", "配置文件路径（默认先找 appsettings.json，再找 config.json）")
		baseDir     = flag.String("base", "", "基准目录（静态站与数据库相对路径的根，默认可执行文件目录）")
		showVersion = flag.Bool("version", false, "显示版本号后退出")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println("durlinks-server " + AppVersion)
		return
	}

	enableUTF8Console()

	log.SetFlags(log.LstdFlags)
	logf := func(format string, args ...any) { log.Printf(format, args...) }

	base := *baseDir
	if base == "" {
		exe, err := os.Executable()
		if err == nil {
			base = filepath.Dir(exe)
		} else {
			base, _ = os.Getwd()
		}
	}
	absBase, err := filepath.Abs(base)
	if err == nil {
		base = absBase
	}
	// Background mode (start.bat default): also write a copy of the logs to logs/server.log
	// so they remain inspectable after the window is closed.
	enableDetachedLogging(base)

	cfgPath := *configPath
	if cfgPath == "" {
		for _, candidate := range []string{"appsettings.json", "config.json"} {
			p := ResolvePath(base, candidate)
			if fileExists(p) {
				cfgPath = p
				break
			}
		}
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		log.Fatalf("配置加载失败: %v", err)
	}

	// JWT secret: use directly when configured and valid; generate and write back when
	// unset or still a placeholder, so the package works right after extraction
	// (double-clicking start.bat on Windows needs no manual rename/secret entry).
	secret, secretPath, err := EnsureJWTSecret(cfg, cfgPath, base)
	if err != nil {
		log.Fatalf("JWT 密钥配置无效: %v", err)
	}
	if secretPath != "" {
		logf("已生成随机 JWT 密钥并写入 %s（该文件含密钥，请勿外传）", secretPath)
	}

	db, err := OpenDB(cfg, base)
	if err != nil {
		log.Fatalf("数据库打开失败: %v", err)
	}
	defer db.Close()
	if err := db.Init(logf); err != nil {
		log.Fatalf("数据库初始化失败: %v", err)
	}
	provider := cfg.Database.Provider
	target := cfg.Database.Path
	if provider == "postgres" {
		target = "PostgreSQL"
	}
	logf("数据库就绪：%s %s", provider, target)

	app := &App{
		db:         db,
		auth:       NewAuth(secret),
		captcha:    NewCaptchaStore(),
		loginGuard: newLoginLimiter(),
		// Global per-real-IP rate limit: limiting only by IP+username lets an attacker
		// bypass by switching usernames, gaining 9 free guesses per name. Cap the total
		// volume per IP instead.
		loginIPGuard:    newQueryLimiter(5*time.Minute, 60),
		captchaGuard:    newQueryLimiter(5*time.Minute, 20),
		captchaGenGuard: newQueryLimiter(time.Minute, 90),
		mfaGuard:        newQueryLimiter(10*time.Minute, 30),
		stepUpGuard:     newLoginLimiter(),
		llmProbeGuard:   newQueryLimiter(time.Minute, 10),
		submitGuard:     newQueryLimiter(10*time.Minute, 5),
		shareBoxGuard:   newQueryLimiter(10*time.Minute, 20),
		shareBoxDaily:   newShareBoxDailyLimiter(),
		cfg:             cfg,
		webMode:         cfg.Web.Mode,
		adminWebMode:    cfg.Web.AdminMode,
		baseDir:         base,
		userSite:        ResolvePath(base, cfg.StaticFiles.UserDir),
		adminSite:       ResolvePath(base, cfg.StaticFiles.AdminDir),
		publicPort:      cfg.Ports.Public,
		adminPort:       cfg.Ports.Admin,
	}

	listenHost := cfg.Kestrel.Host
	if strings.TrimSpace(listenHost) == "" {
		listenHost = "localhost"
	}
	bindHost := "127.0.0.1"
	if listenHost == "0.0.0.0" {
		bindHost = "0.0.0.0"
	}

	publicSrv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", bindHost, app.publicPort),
		Handler:           app.publicHandler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,  // Anti-Slowloris: stalled requests are cut off
		WriteTimeout:      300 * time.Second, // Allow ample time for large export/import
		IdleTimeout:       120 * time.Second, // Reclaim idle connections
		MaxHeaderBytes:    1 << 20,
	}
	adminSrv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", bindHost, app.adminPort),
		Handler:           app.adminHandler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       120 * time.Second, // The admin side uploads large Excel files
		WriteTimeout:      300 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	// Bind explicitly first, then hand over to Serve: a port conflict errors out immediately,
	// and the "probe the port after startup" hack — which races the goroutines and produces
	// false warnings — is no longer needed.
	publicLn, err := net.Listen("tcp", publicSrv.Addr)
	if err != nil {
		log.Fatalf("用户端监听失败(%s): %v（端口被占用时改 appsettings.json 的 ports.public）", publicSrv.Addr, err)
	}
	adminLn, err := net.Listen("tcp", adminSrv.Addr)
	if err != nil {
		_ = publicLn.Close()
		log.Fatalf("管理端监听失败(%s): %v（端口被占用时改 appsettings.json 的 ports.admin）", adminSrv.Addr, err)
	}

	// Scheduled link checks: a one-minute ticker that submits a queue task when
	// the configured interval has elapsed (off by default, configured in the
	// task center). The queue worker runs submitted tasks serially.
	app.startCheckQueueWorker()
	app.startCheckScheduler()
	// Retention sweep for CheckHistory / AuditLog / ClickDaily: once at
	// startup, then daily (jobs.go).
	app.startRetentionCleanup()

	// Print the entry URLs before deciding whether to detach: after detaching, output
	// to the window stops.
	logf("Public site http://localhost:%d (read-only)", app.publicPort)
	logf("Admin console http://localhost:%d (full access)", app.adminPort)

	// start.bat sets DURLINKS_DETACH=1 by default: after both ports bind successfully the
	// console is detached, so closing the cmd window does not stop the service.
	detachConsoleIfRequested(logf)

	errCh := make(chan error, 2)
	go func() {
		if err := publicSrv.Serve(publicLn); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("用户端启动失败(%s): %w", publicSrv.Addr, err)
		}
	}()
	go func() {
		if err := adminSrv.Serve(adminLn); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("管理端启动失败(%s): %w", adminSrv.Addr, err)
		}
	}()

	// Foreground debug mode (start.bat fg) sets DURLINKS_WATCH_PARENT=1: closing the console
	// window exits cmd first and stops the service, handy while tweaking config with logs visible.
	quit := make(chan struct{}, 1)
	if os.Getenv("DURLINKS_WATCH_PARENT") != "" {
		go watchParent(quit, logf)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		log.Fatalf("服务异常: %v", err)
	case <-stop:
		logf("收到退出信号，正在关闭…")
	case <-quit:
		logf("正在关闭…")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = publicSrv.Shutdown(ctx)
	_ = adminSrv.Shutdown(ctx)
}

// ---------- Middleware ----------

// portGuard makes the public port read-only: GET only, with the API limited to public search endpoints.
func (a *App) portGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Lowercase first, like authMiddleware does: the public-endpoint checks
		// below are all case-sensitive, so without this /API/LINKS would be
		// treated as a non-public API path and rejected with 403.
		path := strings.ToLower(r.URL.Path)
		isAPI := strings.HasPrefix(path, "/api")
		if isAPI {
			// Submission is the only write operation allowed on the public port; the path is
			// hardcoded and never widened to any prefix. The click beacon is the one
			// addition: POST /api/links/{id}/click, matched by shape so no other
			// /api/links/* write slips through. 收纳箱 share minting
			// (POST /api/share-box, exact path) is the third: it only
			// stores ids of already-public links, rate-limited per IP.
			// 问题反馈 (POST /api/feedback, exact path) is the fourth:
			// switchable, per-IP hourly capped, JSON-only.
			if r.Method == http.MethodPost && (path == "/api/submit" || path == "/api/share-box" || path == "/api/feedback" ||
				(strings.HasPrefix(path, "/api/links/") && strings.HasSuffix(path, "/click"))) {
				next.ServeHTTP(w, r)
				return
			}
			// GET /api/me is the exact-path addition for the native
			// client: it only introspects the caller's own token
			// (api_tokens.go) and unlocks no public data.
			// /api/site-info and /api/version are the other exact
			// paths: anonymous display data / version probe for
			// client startup (public_site_info.go).
			isPublicAPI := strings.HasPrefix(path, "/api/links") ||
				strings.HasPrefix(path, "/api/filters") ||
				strings.HasPrefix(path, "/api/libraries") ||
				path == "/api/me" ||
				path == "/api/site-info" ||
				path == "/api/version"
			if r.Method != http.MethodGet || !isPublicAPI {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("只读端口：仅允许公开搜索的 GET 请求"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// authCookieName is the login cookie used for page navigation and download entry points
// (shares the same JWT and TokenVersion as Bearer).
const authCookieName = "durlinks_token"

// authMiddleware validates the admin JWT (login/captcha/static assets pass through).
func (a *App) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.ToLower(r.URL.Path)
		if !strings.HasPrefix(path, "/api") ||
			path == "/api/auth/login" ||
			path == "/api/auth/mfa/login" ||
			path == "/api/auth/captcha" ||
			path == "/api/auth/captcha/image" ||
			path == "/api/auth/mfa/check" {
			next.ServeHTTP(w, r)
			return
		}
		header := r.Header.Get("Authorization")
		token := ""
		if strings.HasPrefix(strings.ToLower(header), "bearer ") {
			token = strings.TrimSpace(header[7:])
		}
		// API Token (native client, api_tokens.go): a dl_-prefixed Bearer
		// credential acts as its owner account with a read/write scope.
		// Header only — the cookie fallback below stays JWT-only, so a
		// token planted in a cookie can never authenticate. Token
		// management, credential self-service, user-management
		// writes, backup/restore, and notify config writes/tests
		// refuse token callers; read-scope tokens may only
		// GET/HEAD and may not export/download bulk data.
		if strings.HasPrefix(token, apiTokenPrefix) {
			tok, u, err := a.authenticateApiToken(token)
			if err == errApiTokenInvalid {
				writeErr(w, http.StatusUnauthorized, "API Token 无效或已过期")
				return
			}
			if err != nil {
				writeInternalErr(w, err)
				return
			}
			if apiTokenForbiddenPath(path, r.Method) {
				writeErr(w, http.StatusForbidden, "API Token 不能执行此操作，请使用登录会话")
				return
			}
			if tok.Scope == apiTokenScopeRead {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					writeErr(w, http.StatusForbidden, "只读 API Token 不能执行写操作")
					return
				}
				if readTokenExportPath(path) {
					writeErr(w, http.StatusForbidden, "只读 API Token 不能导出或下载数据")
					return
				}
			}
			ctx := context.WithValue(r.Context(), claimsKey, claimsForApiToken(tok, u))
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		// Download entry points (xlsx export, import template) are direct <a href> navigations
		// and cannot carry an Authorization header. The cookie is used for read-only requests
		// only: write operations always require Bearer, leaving no opening for cross-site forms
		// (the cookie itself is already SameSite=Strict + HttpOnly; this adds one more layer).
		if token == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			if c, err := r.Cookie(authCookieName); err == nil {
				token = strings.TrimSpace(c.Value)
			}
		}
		if token == "" {
			writeErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		claims, err := a.auth.ParseToken(token)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "登录已过期，请重新登录")
			return
		}
		// Live checks: the user still exists and the token version is current (a password
		// change bumps it), and the role claim is overridden from the database, so old
		// tokens cannot survive account deletion, demotion, or password changes.
		u, err := a.findUserByUsername(claims.UniqueName)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		// NameID must match the row found by username: after an account is
		// deleted and the same name re-created, the new row has a different
		// Id (and possibly the same TokenVersion), and the old token must
		// not revive against it. Disabled accounts are rejected here too,
		// so a token minted before suspension dies at the next request
		// even if the disable-time TokenVersion bump was somehow missed.
		if u == nil || u.Disabled || u.TokenVersion != claims.TokenVersion || claims.NameID != itoa(u.ID) {
			writeErr(w, http.StatusUnauthorized, "登录状态已失效，请重新登录")
			return
		}
		claims.Role = u.Role.String()
		ctx := context.WithValue(r.Context(), claimsKey, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// superAdminOnly restricts to the super admin (user management).
func superAdminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := claimsFrom(r)
		if claims == nil || claims.Role != "SuperAdmin" {
			writeErr(w, http.StatusForbidden, "需要超级管理员权限")
			return
		}
		h(w, r)
	}
}

// securityHeadersMW applies uniform security headers: block MIME sniffing, prevent
// iframe framing (clickjacking), and restrict scripts/forms to same-origin.
//
// Pages heavily use inline onclick and style attributes (existing SSR template style),
// so script-src / style-src must keep 'unsafe-inline'; even so, cross-origin scripts,
// cross-origin form posts, and iframe embedding are all blocked.
// Note: when web.mode=static serves a static site build, wasm-unsafe-eval needs
// to be allowed as well.
//
// connect-src differs per site: the public site only talks to itself, but the
// admin console's browser-source check worker (admin.js) must fetch arbitrary
// link URLs to probe them, so the admin policy allows outbound http:/https:
// connections — the same allowance img-src already has for site favicons.
// Scripts, frames and form posts stay same-origin on both sites; the loosened
// connect-src only lets page JS open network connections, which is exactly
// what a client-side probe is.
func (a *App) securityHeadersMW(next http.Handler, connectSrc string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			// img-src keeps https:/http: because the link list renders each site's own
			// favicon straight from that site (site_icon.go); scripts, frames and form
			// posts stay same-origin.
			"default-src 'self'; img-src 'self' data: https: http:; style-src 'self' 'unsafe-inline'; "+
				"script-src 'self' 'unsafe-inline'; connect-src "+connectSrc+"; "+
				"frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

func (a *App) recoverMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic: %v %s %s", rec, r.Method, r.URL.Path)
				writeErr(w, http.StatusInternalServerError, "服务器内部错误")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *App) logMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if d := time.Since(start); d > 1500*time.Millisecond {
			log.Printf("慢请求 %s %s %v", r.Method, r.URL.Path, d)
		}
	})
}

// ---------- Routes ----------

func (a *App) apiRoutes(admin bool) *http.ServeMux {
	mux := http.NewServeMux()

	// Public
	mux.HandleFunc("GET /api/links", a.handlePublicLinks)
	mux.HandleFunc("GET /api/filters", a.handleFilters)
	mux.HandleFunc("GET /api/libraries", a.handlePublicLibraries)
	mux.HandleFunc("GET /api/auth/captcha", a.handleCaptcha)
	mux.HandleFunc("GET /api/auth/captcha/image", a.handleCaptchaImage)
	mux.HandleFunc("GET /api/auth/mfa/check", a.handleMfaCheck)
	mux.HandleFunc("POST /api/auth/login", a.handleLogin)
	mux.HandleFunc("POST /api/auth/mfa/login", a.handleMfaLogin)

	if !admin {
		// Token introspection for the native client (api_tokens.go):
		// public port only; the admin port has /api/auth/me instead.
		mux.HandleFunc("GET /api/me", a.handlePublicMe)
		// Client startup probes (public_site_info.go): branding /
		// switches and version, anonymous and maintenance-proof.
		mux.HandleFunc("GET /api/site-info", a.handlePublicSiteInfo)
		mux.HandleFunc("GET /api/version", a.handlePublicVersion)
		// Public submissions: POST; all other endpoints on the read-only port are GET.
		mux.HandleFunc("POST /api/submit", a.handleSubmitLink)
		// Click beacon for the hot list: counts a main-URL click, returns 204.
		mux.HandleFunc("POST /api/links/{id}/click", a.handleLinkClick)
		// 收纳箱分享: mint a share code for publicly visible links.
		mux.HandleFunc("POST /api/share-box", a.handleCreateShareBox)
		// 问题反馈: visitor feedback, handled in 前端管理.
		mux.HandleFunc("POST /api/feedback", a.handleCreateFeedback)
		return mux
	}

	// Logout is registered on the admin side only: cookies are not port-isolated, so if the
	// public port exposed this endpoint, unauthenticated requests could clear the admin
	// side's same-named cookie across platforms.
	mux.HandleFunc("POST /api/auth/logout", a.handleLogout)

	// Accounts
	mux.HandleFunc("GET /api/auth/me", a.handleMe)
	mux.HandleFunc("POST /api/auth/mfa/disable", a.handleMfaDisable)
	mux.HandleFunc("POST /api/auth/password", a.handleChangePassword)
	mux.HandleFunc("POST /api/auth/mfa/setup", a.handleMfaSetup)
	mux.HandleFunc("POST /api/auth/mfa/verify", a.handleMfaVerify)
	mux.HandleFunc("GET /api/auth/users", superAdminOnly(a.handleListUsers))
	// User-management writes refuse API-token callers (middleware +
	// refuseApiTokenCaller): a leaked super-admin token must not be
	// able to plant a new admin account as a back door.
	mux.HandleFunc("POST /api/auth/users", superAdminOnly(refuseApiTokenCaller(a.handleCreateUser)))
	mux.HandleFunc("DELETE /api/auth/users/{id}", superAdminOnly(refuseApiTokenCaller(a.handleDeleteUser)))
	mux.HandleFunc("POST /api/auth/users/{id}/reset-password", superAdminOnly(refuseApiTokenCaller(a.handleResetUserPassword)))
	mux.HandleFunc("POST /api/auth/users/{id}/role", superAdminOnly(refuseApiTokenCaller(a.handleChangeUserRole)))
	mux.HandleFunc("POST /api/auth/users/{id}/disabled", superAdminOnly(refuseApiTokenCaller(a.handleSetUserDisabled)))
	mux.HandleFunc("POST /api/auth/users/{id}/mfa-disable", superAdminOnly(refuseApiTokenCaller(a.handleDisableUserMfa)))

	// API Tokens (native client): any signed-in admin manages their own;
	// super admins see and may revoke everyone's. JWT session only —
	// authMiddleware refuses API-token callers on these paths.
	mux.HandleFunc("GET /api/admin/api-tokens", a.handleListApiTokens)
	mux.HandleFunc("POST /api/admin/api-tokens", a.handleCreateApiToken)
	mux.HandleFunc("DELETE /api/admin/api-tokens/{id}", a.handleDeleteApiToken)

	// Dashboard
	mux.HandleFunc("GET /api/admin/stats", a.handleStats)

	// Audit log: super-admin only (contains IPs and the full operation
	// trail), same tier as LLM configs / user management.
	mux.HandleFunc("GET /api/admin/audit-logs", superAdminOnly(a.handleListAuditLogs))
	mux.HandleFunc("GET /api/admin/audit-logs/filters", superAdminOnly(a.handleAuditLogFilters))
	mux.HandleFunc("GET /api/admin/audit-logs/export", superAdminOnly(a.handleExportAuditLogs))
	mux.HandleFunc("GET /api/admin/theme", a.handleGetThemes)
	mux.HandleFunc("PUT /api/admin/theme/me", a.handleSaveMyTheme)
	mux.HandleFunc("PUT /api/admin/theme", superAdminOnly(a.handleSaveThemes))
	mux.HandleFunc("GET /api/admin/site-info", a.handleGetSiteInfo)
	mux.HandleFunc("PUT /api/admin/site-info", superAdminOnly(a.handleSaveSiteInfo))
	mux.HandleFunc("POST /api/admin/site-info/logo", superAdminOnly(a.handleUploadBrandIcon("logo")))
	mux.HandleFunc("DELETE /api/admin/site-info/logo", superAdminOnly(a.handleClearBrandIcon("logo")))
	mux.HandleFunc("POST /api/admin/site-info/favicon", superAdminOnly(a.handleUploadBrandIcon("favicon")))
	mux.HandleFunc("DELETE /api/admin/site-info/favicon", superAdminOnly(a.handleClearBrandIcon("favicon")))

	// Links
	mux.HandleFunc("GET /api/admin/links", a.handleAdminLinks)
	mux.HandleFunc("POST /api/admin/links", a.handleCreateLink)
	mux.HandleFunc("PUT /api/admin/links/{id}", a.handleUpdateLink)
	mux.HandleFunc("DELETE /api/admin/links/{id}", a.handleSoftDelete)
	mux.HandleFunc("PATCH /api/admin/links/{id}/hidden", a.handleSetHidden)
	mux.HandleFunc("POST /api/admin/links/{id}/star", a.handleSetStarred)
	// Per-link probe history (CheckHistory), admin-only like the other
	// probe details; hidden-library and soft-deleted links included.
	mux.HandleFunc("GET /api/admin/links/{id}/check-history", a.handleAdminLinkCheckHistory)
	mux.HandleFunc("POST /api/admin/links/batch/star", a.handleBatchStarred)
	mux.HandleFunc("POST /api/admin/links/{id}/manual-ok", a.handleSetManualOk)
	mux.HandleFunc("POST /api/admin/links/batch/manual-ok", a.handleBatchManualOk)
	mux.HandleFunc("POST /api/admin/links/{id}/content-confirm", a.handleConfirmContentChange)
	mux.HandleFunc("POST /api/admin/links/featured/order", a.handleFeaturedOrder)
	mux.HandleFunc("PATCH /api/admin/links/batch/hidden", a.handleBatchHidden)
	mux.HandleFunc("DELETE /api/admin/links/batch", a.handleBatchDelete)
	mux.HandleFunc("POST /api/admin/links/move", a.handleMoveLinks)
	mux.HandleFunc("POST /api/admin/links/copy", a.handleCopyLinks)
	mux.HandleFunc("POST /api/admin/links/dedupe", a.handleDedupe)
	mux.HandleFunc("POST /api/admin/links/undo", a.handleUndo)

	// Site icons (favicon) shown before every link title: resolved in the background
	// when a link is saved, and back-filled for existing rows on demand.
	mux.HandleFunc("GET /api/admin/link-icons", a.handleLinkIcons)
	mux.HandleFunc("POST /api/admin/link-icons/run", a.handleRunIconBackfill)
	mux.HandleFunc("GET /api/admin/link-icons/status", a.handleIconStatus)
	mux.HandleFunc("POST /api/admin/link-icons/cancel", a.handleCancelIconBackfill)
	mux.HandleFunc("POST /api/admin/submissions/{id}/approve", a.handleApproveSubmission)
	mux.HandleFunc("POST /api/admin/submissions/{id}/reject", a.handleRejectSubmission)
	// Submission batches: view and review as a whole by batch
	mux.HandleFunc("GET /api/admin/submissions/batches", a.handleAdminSubmissionBatches)
	mux.HandleFunc("POST /api/admin/submissions/batches/decide", a.handleAdminBatchDecide)
	mux.HandleFunc("GET /api/admin/submissions/batches/{id}", a.handleAdminSubmissionBatchDetail)
	mux.HandleFunc("POST /api/admin/submissions/batches/{id}/recognize", a.handleRecognizeSubmissionBatch)
	mux.HandleFunc("POST /api/admin/submissions/batches/{id}/approve", a.handleAdminBatchDecision)
	mux.HandleFunc("POST /api/admin/submissions/batches/{id}/reject", a.handleAdminBatchDecision)
	// Submission IP white/blacklists and submission-count leaderboard
	mux.HandleFunc("GET /api/admin/submissions/ips", a.handleAdminIPStats)
	mux.HandleFunc("POST /api/admin/submissions/ips", a.handleAdminSetIPRule)
	mux.HandleFunc("DELETE /api/admin/submissions/ips/{ip}", a.handleAdminDeleteIPRule)
	// 问题反馈 handling （前端管理 → 问题反馈）: same permission as submissions.
	mux.HandleFunc("GET /api/admin/feedback", a.handleListFeedback)
	mux.HandleFunc("POST /api/admin/feedback/{id}/handled", a.handleMarkFeedbackHandled)
	mux.HandleFunc("DELETE /api/admin/feedback/{id}", a.handleDeleteFeedback)
	// Notification channels (DingTalk / email)
	mux.HandleFunc("GET /api/admin/notify", superAdminOnly(a.handleGetNotifyConfig))
	mux.HandleFunc("PUT /api/admin/notify", superAdminOnly(a.handleSaveNotifyConfig))
	mux.HandleFunc("POST /api/admin/notify/test", superAdminOnly(a.handleTestNotify))
	mux.HandleFunc("POST /api/admin/notify/digest/test", superAdminOnly(a.handleTestDigest))
	mux.HandleFunc("POST /api/admin/import/links", a.handleImportLinks)
	mux.HandleFunc("POST /api/admin/import/links/parse", a.handleParseLinks)

	// AI recognition tasks (task center): submit, preview, edit, delete, import
	mux.HandleFunc("GET /api/admin/import/tasks", a.handleListImportTasks)
	mux.HandleFunc("POST /api/admin/import/tasks", a.handleCreateImportTask)
	mux.HandleFunc("POST /api/admin/import/tasks/batch-import", a.handleBatchImportTasks)
	mux.HandleFunc("POST /api/admin/import/tasks/apply-default-library", a.handleApplyTaskDefaultLibrary)
	mux.HandleFunc("GET /api/admin/import/tasks/{id}", a.handleGetImportTask)
	mux.HandleFunc("PUT /api/admin/import/tasks/{id}", a.handleUpdateImportTask)
	mux.HandleFunc("DELETE /api/admin/import/tasks/{id}", a.handleDeleteImportTask)
	mux.HandleFunc("POST /api/admin/import/tasks/{id}/retry", a.handleRetryImportTask)
	mux.HandleFunc("POST /api/admin/import/tasks/{id}/import", a.handleImportImportTask)
	mux.HandleFunc("POST /api/admin/import/tasks/{id}/cancel", a.handleCancelImportTask)

	// Data backup / restore (super admin only)
	mux.HandleFunc("GET /api/admin/data/backups", superAdminOnly(a.handleListBackups))
	mux.HandleFunc("POST /api/admin/data/backup", superAdminOnly(a.handleCreateBackup))
	mux.HandleFunc("GET /api/admin/data/backups/{name}", superAdminOnly(a.handleDownloadBackup))
	mux.HandleFunc("DELETE /api/admin/data/backups/{name}", superAdminOnly(a.handleDeleteBackup))
	mux.HandleFunc("POST /api/admin/data/restore", superAdminOnly(a.handleRestoreBackup))

	// Link validity checks (manual / scheduled / AI-assisted)
	mux.HandleFunc("GET /api/admin/checks", a.handleListChecks)
	mux.HandleFunc("POST /api/admin/checks/run", a.handleRunChecks)
	mux.HandleFunc("GET /api/admin/checks/status", a.handleCheckStatus)
	mux.HandleFunc("POST /api/admin/checks/cancel", a.handleCancelChecks)
	mux.HandleFunc("POST /api/admin/checks/analyze", a.handleAnalyzeChecks)
	mux.HandleFunc("GET /api/admin/checks/settings", a.handleGetCheckSettings)
	mux.HandleFunc("PUT /api/admin/checks/settings", a.handleSaveCheckSettings)
	// Check-task queue: list / detail / pause / resume / stop / cancel.
	mux.HandleFunc("GET /api/admin/checks/tasks", a.handleListCheckTasks)
	mux.HandleFunc("GET /api/admin/checks/tasks/{id}", a.handleGetCheckTask)
	mux.HandleFunc("POST /api/admin/checks/tasks/{id}/pause", a.handlePauseCheckTask)
	mux.HandleFunc("POST /api/admin/checks/tasks/{id}/resume", a.handleResumeCheckTask)
	mux.HandleFunc("POST /api/admin/checks/tasks/{id}/stop", a.handleStopCheckTask)
	mux.HandleFunc("POST /api/admin/checks/tasks/{id}/cancel", a.handleCancelCheckTask)
	// Browser-source checks (part 2): the admin page claims a browser task,
	// probes the URLs itself and reports the outcomes back.
	mux.HandleFunc("POST /api/admin/checks/tasks/{id}/claim", a.handleClaimBrowserCheckTask)
	mux.HandleFunc("POST /api/admin/checks/tasks/{id}/heartbeat", a.handleHeartbeatBrowserCheckTask)
	mux.HandleFunc("POST /api/admin/checks/tasks/{id}/results", a.handleReportBrowserCheckResults)

	// Publish libraries
	mux.HandleFunc("GET /api/admin/libraries", a.handleAdminLibraries)
	mux.HandleFunc("POST /api/admin/libraries", a.handleCreateLibrary)
	mux.HandleFunc("PUT /api/admin/libraries/{id}", a.handleUpdateLibrary)
	mux.HandleFunc("POST /api/admin/libraries/channel", a.handleSetAllLibraryChannel)
	mux.HandleFunc("POST /api/admin/libraries/order", a.handleReorderLibraries)
	mux.HandleFunc("POST /api/admin/libraries/{id}/delete", a.handleDeleteLibrary)
	mux.HandleFunc("DELETE /api/admin/libraries/{id}", a.handleDeleteLibraryLegacy)

	// Category dictionaries
	mux.HandleFunc("GET /api/admin/categories", a.handleCategories)
	mux.HandleFunc("POST /api/admin/categories/{kind}", a.handleCreateCategory)
	mux.HandleFunc("PUT /api/admin/categories/{kind}", a.handleRenameCategory)
	mux.HandleFunc("DELETE /api/admin/categories/{kind}", a.handleDeleteCategory)
	mux.HandleFunc("GET /api/admin/categories/{kind}/empty", a.handleEmptyCategories)
	mux.HandleFunc("POST /api/admin/categories/{kind}/batch-delete", a.handleBatchDeleteCategories)
	mux.HandleFunc("POST /api/admin/categories/{kind}/merge", a.handleMergeCategory)
	mux.HandleFunc("POST /api/admin/categories/{kind}/merge-case-duplicates", a.handleMergeCaseDuplicates)
	mux.HandleFunc("POST /api/admin/categories/tags/normalize", a.handleNormalizeTags)

	// LLM configs
	mux.HandleFunc("GET /api/admin/llm/configs", superAdminOnly(a.handleListLlmConfigs))
	mux.HandleFunc("POST /api/admin/llm/configs", superAdminOnly(a.handleSaveLlmConfig))
	mux.HandleFunc("DELETE /api/admin/llm/configs/{id}", superAdminOnly(a.handleDeleteLlmConfig))
	mux.HandleFunc("POST /api/admin/llm/configs/{id}/default", superAdminOnly(a.handleSetDefaultLlmConfig))
	mux.HandleFunc("POST /api/admin/llm/configs/{id}/model", superAdminOnly(a.handleSetLlmModel))
	mux.HandleFunc("GET /api/admin/llm/config", superAdminOnly(a.handleGetLlmConfig))
	mux.HandleFunc("PUT /api/admin/llm/config", superAdminOnly(a.handleLegacySetLlmConfig))
	mux.HandleFunc("POST /api/admin/llm/test", superAdminOnly(a.handleTestLlm))
	mux.HandleFunc("POST /api/admin/llm/test-all", superAdminOnly(a.handleTestAllLlm))
	mux.HandleFunc("POST /api/admin/llm/models", superAdminOnly(a.handleListLlmModels))

	// Import / export (Excel)
	mux.HandleFunc("GET /api/admin/import/template", a.handleImportTemplate)
	mux.HandleFunc("POST /api/admin/import/excel", a.handleImportExcel)
	mux.HandleFunc("POST /api/admin/import/excel/jobs", a.handleStartExcelImport)
	mux.HandleFunc("GET /api/admin/import/excel/jobs/status", a.handleExcelImportStatus)
	mux.HandleFunc("POST /api/admin/import/excel/jobs/cancel", a.handleCancelExcelImport)
	mux.HandleFunc("POST /api/admin/import/replace-hidden", a.handleReplaceHiddenLinks)
	mux.HandleFunc("POST /api/admin/import/bookmarks", a.handleImportBookmarks)
	mux.HandleFunc("POST /api/admin/import/opml", a.handleImportOPML)
	mux.HandleFunc("GET /api/admin/export/opml", superAdminOnly(a.handleExportOPML))
	mux.HandleFunc("GET /api/admin/ai/enrich/export", superAdminOnly(a.handleExportEnriched))

	// AI enrichment
	mux.HandleFunc("POST /api/admin/ai/enrich/{id}", a.handleEnrich)
	mux.HandleFunc("POST /api/admin/ai/enrich/batch", a.handleStartBatchEnrich)
	mux.HandleFunc("GET /api/admin/ai/enrich/batch/status", a.handleBatchEnrichStatus)
	mux.HandleFunc("POST /api/admin/ai/enrich/batch/cancel", a.handleCancelBatchEnrich)

	// Export data package (zip)
	mux.HandleFunc("POST /api/admin/export/package", superAdminOnly(a.handleExportPackage))
	// Import a previously exported backup package (zip); SuperAdmin only.
	mux.HandleFunc("POST /api/admin/import/package", superAdminOnly(a.handleImportPackage))

	// Unimplemented endpoints uniformly return 501 + explicit JSON, so the frontend never gets HTML
	mux.HandleFunc("/api/admin/", a.notImplemented)

	return mux
}

func (a *App) notImplemented(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusNotImplemented, "该接口在 Go 版服务端尚未实现："+r.Method+" "+r.URL.Path)
}

// staticHandler serves the static site for non-/api requests.
func (a *App) staticHandler(root string, isPublic bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(strings.ToLower(r.URL.Path), "/api") {
			http.NotFound(w, r)
			return
		}
		if !a.serveStatic(w, r, root, isPublic) {
			http.NotFound(w, r)
		}
	})
}

func (a *App) publicHandler() http.Handler {
	mux := a.apiRoutes(false)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(strings.ToLower(path), "/api") {
			mux.ServeHTTP(w, r)
			return
		}
		// Conventional icon locations, fetched by clients that never parse HTML.
		if path == "/favicon.ico" || path == "/apple-touch-icon.png" {
			if !a.serveBrandAsset(w, r, strings.TrimPrefix(path, "/")) {
				serveEmbeddedFile(w, r, webAssets, "web/static", strings.TrimPrefix(path, "/"))
			}
			return
		}
		// RSS feeds (latest / ?featured=1 / ?hot=1), public port only.
		if path == "/rss.xml" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			a.handleRSS(w, r)
			return
		}
		// 收纳箱分享页 /s/{code}: server-rendered in both web modes,
		// public port only (the admin handler never sees it).
		if strings.HasPrefix(path, "/s/") {
			a.handleSharePage(w, r)
			return
		}
		// go mode: the public site is rendered directly by Go, with no frontend build artifacts
		if a.webMode == "go" {
			switch {
			case path == "/" || path == "/index.html":
				a.handleWebIndex(w, r)
				return
			case strings.HasPrefix(path, "/assets/"):
				a.handleWebAssets(w, r)
				return
			}
			// A real file under the static dir still wins; anything else is
			// an unknown frontend path (e.g. an admin /console URL typed on
			// the public port) and goes to the homepage instead of a bare
			// 404. 302, not 301: a path that later becomes real (e.g. the
			// /l/{id} share pages) must not stay cached as a redirect.
			if a.serveStatic(w, r, a.userSite, true) {
				return
			}
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		a.staticHandler(a.userSite, true).ServeHTTP(w, r)
	})
	return a.securityHeadersMW(a.recoverMW(a.logMW(a.portGuard(handler))), "'self'")
}

func (a *App) adminHandler() http.Handler {
	mux := a.apiRoutes(true)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(strings.ToLower(path), "/api") {
			mux.ServeHTTP(w, r)
			return
		}
		// Conventional icon locations, fetched by clients that never parse HTML.
		if path == "/favicon.ico" || path == "/apple-touch-icon.png" {
			if !a.serveBrandAsset(w, r, strings.TrimPrefix(path, "/")) {
				serveEmbeddedFile(w, r, adminAssets, "webadmin/static", strings.TrimPrefix(path, "/"))
			}
			return
		}
		// Bookmarklet collect page (G1): server-rendered in both web
		// modes — it is a landing page, not part of the console SPA.
		if path == "/collect" {
			a.handleCollectPage(w, r)
			return
		}
		// go mode: the admin console is server-rendered (templates + embed)
		if a.adminWebMode == "go" {
			switch {
			case path == "/" || path == "/login" || path == "/login.html":
				a.handleAdminLoginPage(w, r)
				return
			case path == "/mfa":
				a.handleMfaPage(w, r)
				return
			case path == "/console" || path == "/console/":
				a.handleConsole(w, r)
				return
			case path == "/console/logout":
				a.handleConsoleLogout(w, r)
				return
			case strings.HasPrefix(path, "/console/assets/"):
				a.handleAdminAssets(w, r)
				return
			}
		}
		a.staticHandler(a.adminSite, false).ServeHTTP(w, r)
	})
	return a.securityHeadersMW(a.recoverMW(a.logMW(a.authMiddleware(handler))), "'self' http: https:")
}

func randomSecret(n int) string {
	return randomToken() + randomToken()[:max(0, n-32)]
}
