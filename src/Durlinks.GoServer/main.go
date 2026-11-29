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
	"syscall"
	"time"
)

type ctxKey int

const claimsKey ctxKey = 1

type App struct {
	db           *DB
	auth         *Auth
	captcha      *CaptchaStore
	loginGuard   *loginLimiter
	loginIPGuard *queryLimiter
	// captchaGuard 只统计验证码错误，独立于账号密码失败计数：
	// 验证码填错不该把目标账号锁死，但也不能让脚本无限制试验证码。
	captchaGuard *queryLimiter
	mfaGuard     *queryLimiter
	submitGuard  *queryLimiter
	cfg          *Config
	baseDir      string
	webMode      string
	adminWebMode string
	userSite     string
	adminSite    string
	publicPort   int
	adminPort    int
}

func (a *App) logf(format string, args ...any) { log.Printf(format, args...) }

// writeInternalErr 统一处理 500：真实错误只写服务器日志，对外返回固定文案，
// 避免把数据库引擎、表名、连接地址、文件路径等内部细节泄露给客户端。
func writeInternalErr(w http.ResponseWriter, err error) {
	log.Printf("[internal] %v", err)
	writeErr(w, http.StatusInternalServerError, "服务器内部错误")
}

// cookieSecure 判断认证 cookie 是否应带 Secure 标志。
// 直连 TLS 或显式配置 CookieSecure 时为 true；反代场景信任 X-Forwarded-Proto。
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
		configPath = flag.String("config", "", "配置文件路径（默认先找 appsettings.json，再找 config.json）")
		baseDir    = flag.String("base", "", "基准目录（静态站与数据库相对路径的根，默认可执行文件目录）")
	)
	flag.Parse()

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
	// 后台模式（start.bat 默认）：日志同时落一份到 logs/server.log，
	// 窗口关掉之后还能查。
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

	// JWT 密钥：已配置且合规则直接用；未配置或仍是占位符则自动生成并写回配置，
	// 保证解压即用（Windows 双击 start.bat 无需手工改名/填密钥）。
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
		// 全局按真实 IP 限速：只按 IP+用户名限流的话，攻击者换用户名就能绕过，
		// 每个用户名白拿 9 次猜测机会。这里给单个 IP 一个总量上限。
		loginIPGuard: newQueryLimiter(5*time.Minute, 60),
		captchaGuard: newQueryLimiter(5*time.Minute, 20),
		mfaGuard:     newQueryLimiter(10*time.Minute, 30),
		submitGuard:  newQueryLimiter(10*time.Minute, 5),
		cfg:          cfg,
		webMode:      cfg.Web.Mode,
		adminWebMode: cfg.Web.AdminMode,
		baseDir:      base,
		userSite:     ResolvePath(base, cfg.StaticFiles.UserDir),
		adminSite:    ResolvePath(base, cfg.StaticFiles.AdminDir),
		publicPort:   cfg.Ports.Public,
		adminPort:    cfg.Ports.Admin,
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
		ReadTimeout:       60 * time.Second,  // 防 Slowloris：卡住读请求会被掐断
		WriteTimeout:      300 * time.Second, // 留足大文件导出/导入的时间
		IdleTimeout:       120 * time.Second, // 空闲连接回收
		MaxHeaderBytes:    1 << 20,
	}
	adminSrv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", bindHost, app.adminPort),
		Handler:           app.adminHandler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       120 * time.Second, // 管理端要传大 Excel
		WriteTimeout:      300 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	// 先显式 bind，再交给 Serve：端口占用能立刻报错，
	// 也不再需要"启动后拨测端口"那种会和 goroutine 抢时序的假警告。
	publicLn, err := net.Listen("tcp", publicSrv.Addr)
	if err != nil {
		log.Fatalf("用户端监听失败(%s): %v（端口被占用时改 appsettings.json 的 ports.public）", publicSrv.Addr, err)
	}
	adminLn, err := net.Listen("tcp", adminSrv.Addr)
	if err != nil {
		_ = publicLn.Close()
		log.Fatalf("管理端监听失败(%s): %v（端口被占用时改 appsettings.json 的 ports.admin）", adminSrv.Addr, err)
	}

	// 先把入口地址打出来，再决定是否脱离控制台：脱离之后窗口里的输出就断了。
	logf("用户端 http://localhost:%d（只读）", app.publicPort)
	logf("管理端 http://localhost:%d（全权限）", app.adminPort)

	// start.bat 默认设 DURLINKS_DETACH=1：端口都绑定成功后脱离控制台，
	// 之后关掉 cmd 窗口不会把服务一起结束。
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

	// 前台调试模式（start.bat fg）设 DURLINKS_WATCH_PARENT=1：关掉控制台窗口时
	// cmd 先退出，服务跟着停，方便边看日志边改配置。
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

// ---------- 中间件 ----------

// portGuard 用户端端口只读：仅 GET，且 API 仅放行公开搜索接口。
func (a *App) portGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		isAPI := strings.HasPrefix(strings.ToLower(path), "/api")
		if isAPI {
			// 投稿是用户端唯一允许的写操作，路径写死，不放宽到任何前缀。
			if r.Method == http.MethodPost && path == "/api/submit" {
				next.ServeHTTP(w, r)
				return
			}
			isPublicAPI := strings.HasPrefix(path, "/api/links") ||
				strings.HasPrefix(path, "/api/filters") ||
				strings.HasPrefix(path, "/api/libraries")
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

// authCookieName 页面导航与下载入口用的登录 cookie（与 Bearer 共用同一个 JWT 与 TokenVersion）。
const authCookieName = "durlinks_token"

// authMiddleware 管理端 JWT 校验（登录/验证码/静态资源放行）。
func (a *App) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.ToLower(r.URL.Path)
		if !strings.HasPrefix(path, "/api") ||
			path == "/api/auth/login" ||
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
		// 下载类入口（导出 xlsx、导入模板）是 <a href> 直接导航，带不了 Authorization 头。
		// cookie 只用于只读请求：写操作一律要求 Bearer，彻底不给跨站表单留口子
		// （cookie 本身已 SameSite=Strict + HttpOnly，这里再加一层）。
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
		// 实时校验：用户仍存在、令牌版本未过期（改密码会 +1），并用库里的角色覆盖 claim，
		// 避免「账号被删/降权/改密后旧令牌继续可用」。
		u, err := a.findUserByUsername(claims.UniqueName)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if u == nil || u.TokenVersion != claims.TokenVersion {
			writeErr(w, http.StatusUnauthorized, "登录状态已失效，请重新登录")
			return
		}
		claims.Role = u.Role.String()
		claims.NameID = itoa(u.ID)
		ctx := context.WithValue(r.Context(), claimsKey, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// superAdminOnly 仅超管可用（用户管理）。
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

// securityHeadersMW 统一安全响应头：防 MIME 嗅探、防被 iframe 嵌套（点击劫持）、
// 限制脚本/表单只能来自本站。
//
// 页面本身大量使用内联 onclick 与 style 属性（SSR 模板的既有写法），
// 所以 script-src / style-src 必须保留 'unsafe-inline'；即便如此，
// 「外域脚本、外域表单提交、被 iframe 嵌套」这三类都已被挡住。
// 注意：web.mode=static 托管静态站产物时需要额外放行 wasm-unsafe-eval。
func (a *App) securityHeadersMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; "+
				"script-src 'self' 'unsafe-inline'; connect-src 'self'; "+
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

// ---------- 路由 ----------

func (a *App) apiRoutes(admin bool) *http.ServeMux {
	mux := http.NewServeMux()

	// 公共
	mux.HandleFunc("GET /api/links", a.handlePublicLinks)
	mux.HandleFunc("GET /api/filters", a.handleFilters)
	mux.HandleFunc("GET /api/libraries", a.handlePublicLibraries)
	mux.HandleFunc("GET /api/auth/captcha", a.handleCaptcha)
	mux.HandleFunc("GET /api/auth/captcha/image", a.handleCaptchaImage)
	mux.HandleFunc("GET /api/auth/mfa/check", a.handleMfaCheck)
	mux.HandleFunc("POST /api/auth/login", a.handleLogin)

	if !admin {
		// 用户端投稿：POST，其余接口在只读端口一律 GET。
		mux.HandleFunc("POST /api/submit", a.handleSubmitLink)
		return mux
	}

	// 登出只在管理端注册：cookie 不按端口隔离，用户端若也暴露该接口，
	// 未认证请求也能跨平台清掉管理端的同名 cookie。
	mux.HandleFunc("POST /api/auth/logout", a.handleLogout)

	// 账号
	mux.HandleFunc("GET /api/auth/me", a.handleMe)
	mux.HandleFunc("POST /api/auth/mfa/disable", a.handleMfaDisable)
	mux.HandleFunc("POST /api/auth/password", a.handleChangePassword)
	mux.HandleFunc("POST /api/auth/mfa/setup", a.handleMfaSetup)
	mux.HandleFunc("POST /api/auth/mfa/verify", a.handleMfaVerify)
	mux.HandleFunc("GET /api/auth/users", superAdminOnly(a.handleListUsers))
	mux.HandleFunc("POST /api/auth/users", superAdminOnly(a.handleCreateUser))

	// 看板
	mux.HandleFunc("GET /api/admin/stats", a.handleStats)

	// 链接
	mux.HandleFunc("GET /api/admin/links", a.handleAdminLinks)
	mux.HandleFunc("POST /api/admin/links", a.handleCreateLink)
	mux.HandleFunc("PUT /api/admin/links/{id}", a.handleUpdateLink)
	mux.HandleFunc("DELETE /api/admin/links/{id}", a.handleSoftDelete)
	mux.HandleFunc("PATCH /api/admin/links/{id}/hidden", a.handleSetHidden)
	mux.HandleFunc("PATCH /api/admin/links/batch/hidden", a.handleBatchHidden)
	mux.HandleFunc("DELETE /api/admin/links/batch", a.handleBatchDelete)
	mux.HandleFunc("POST /api/admin/links/move", a.handleMoveLinks)
	mux.HandleFunc("POST /api/admin/links/copy", a.handleCopyLinks)
	mux.HandleFunc("POST /api/admin/links/dedupe", a.handleDedupe)
	mux.HandleFunc("POST /api/admin/submissions/{id}/approve", a.handleApproveSubmission)
	mux.HandleFunc("POST /api/admin/submissions/{id}/reject", a.handleRejectSubmission)
	// 投稿批次（投稿ID）：按批次查看与整批审核
	mux.HandleFunc("GET /api/admin/submissions/batches", a.handleAdminSubmissionBatches)
	mux.HandleFunc("GET /api/admin/submissions/batches/{id}", a.handleAdminSubmissionBatchDetail)
	mux.HandleFunc("POST /api/admin/submissions/batches/{id}/approve", a.handleAdminBatchDecision)
	mux.HandleFunc("POST /api/admin/submissions/batches/{id}/reject", a.handleAdminBatchDecision)
	// 投稿 IP 白 / 黑名单与提交次数排行
	mux.HandleFunc("GET /api/admin/submissions/ips", a.handleAdminIPStats)
	mux.HandleFunc("POST /api/admin/submissions/ips", a.handleAdminSetIPRule)
	mux.HandleFunc("DELETE /api/admin/submissions/ips/{ip}", a.handleAdminDeleteIPRule)
	// 通知渠道（钉钉 / 邮件）
	mux.HandleFunc("GET /api/admin/notify", superAdminOnly(a.handleGetNotifyConfig))
	mux.HandleFunc("PUT /api/admin/notify", superAdminOnly(a.handleSaveNotifyConfig))
	mux.HandleFunc("POST /api/admin/notify/test", superAdminOnly(a.handleTestNotify))
	mux.HandleFunc("POST /api/admin/import/links", a.handleImportLinks)
	mux.HandleFunc("POST /api/admin/import/links/parse", a.handleParseLinks)

	// 发布库
	mux.HandleFunc("GET /api/admin/libraries", a.handleAdminLibraries)
	mux.HandleFunc("POST /api/admin/libraries", a.handleCreateLibrary)
	mux.HandleFunc("PUT /api/admin/libraries/{id}", a.handleUpdateLibrary)
	mux.HandleFunc("POST /api/admin/libraries/channel", a.handleSetAllLibraryChannel)
	mux.HandleFunc("POST /api/admin/libraries/order", a.handleReorderLibraries)
	mux.HandleFunc("POST /api/admin/libraries/{id}/delete", a.handleDeleteLibrary)
	mux.HandleFunc("DELETE /api/admin/libraries/{id}", a.handleDeleteLibraryLegacy)

	// 分类字典
	mux.HandleFunc("GET /api/admin/categories", a.handleCategories)
	mux.HandleFunc("POST /api/admin/categories/{kind}", a.handleCreateCategory)
	mux.HandleFunc("PUT /api/admin/categories/{kind}", a.handleRenameCategory)
	mux.HandleFunc("DELETE /api/admin/categories/{kind}", a.handleDeleteCategory)
	mux.HandleFunc("POST /api/admin/categories/{kind}/batch-delete", a.handleBatchDeleteCategories)
	mux.HandleFunc("POST /api/admin/categories/tags/normalize", a.handleNormalizeTags)

	// LLM 配置
	mux.HandleFunc("GET /api/admin/llm/configs", a.handleListLlmConfigs)
	mux.HandleFunc("POST /api/admin/llm/configs", a.handleSaveLlmConfig)
	mux.HandleFunc("DELETE /api/admin/llm/configs/{id}", a.handleDeleteLlmConfig)
	mux.HandleFunc("POST /api/admin/llm/configs/{id}/default", a.handleSetDefaultLlmConfig)
	mux.HandleFunc("POST /api/admin/llm/configs/{id}/model", a.handleSetLlmModel)
	mux.HandleFunc("GET /api/admin/llm/config", a.handleGetLlmConfig)
	mux.HandleFunc("PUT /api/admin/llm/config", a.handleLegacySetLlmConfig)
	mux.HandleFunc("POST /api/admin/llm/test", a.handleTestLlm)
	mux.HandleFunc("POST /api/admin/llm/models", a.handleListLlmModels)

	// 导入 / 导出（Excel）
	mux.HandleFunc("GET /api/admin/import/template", a.handleImportTemplate)
	mux.HandleFunc("POST /api/admin/import/excel", a.handleImportExcel)
	mux.HandleFunc("POST /api/admin/import/excel/jobs", a.handleStartExcelImport)
	mux.HandleFunc("GET /api/admin/import/excel/jobs/status", a.handleExcelImportStatus)
	mux.HandleFunc("POST /api/admin/import/excel/jobs/cancel", a.handleCancelExcelImport)
	mux.HandleFunc("GET /api/admin/ai/enrich/export", a.handleExportEnriched)

	// AI 补料
	mux.HandleFunc("POST /api/admin/ai/enrich/{id}", a.handleEnrich)
	mux.HandleFunc("POST /api/admin/ai/enrich/batch", a.handleStartBatchEnrich)
	mux.HandleFunc("GET /api/admin/ai/enrich/batch/status", a.handleBatchEnrichStatus)
	mux.HandleFunc("POST /api/admin/ai/enrich/batch/cancel", a.handleCancelBatchEnrich)

	// 导出数据包（zip）
	mux.HandleFunc("POST /api/admin/export/package", a.handleExportPackage)

	// 其余未实现接口统一返回 501 + 明确 JSON，避免前端拿到 HTML
	mux.HandleFunc("/api/admin/", a.notImplemented)

	return mux
}

func (a *App) notImplemented(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusNotImplemented, "该接口在 Go 版服务端尚未实现："+r.Method+" "+r.URL.Path)
}

// staticHandler 非 /api 请求走静态站。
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
		// go 模式：用户端由 Go 直接渲染，不依赖任何前端产物
		if a.webMode == "go" {
			switch {
			case path == "/" || path == "/index.html":
				a.handleWebIndex(w, r)
				return
			case strings.HasPrefix(path, "/assets/"):
				a.handleWebAssets(w, r)
				return
			}
		}
		a.staticHandler(a.userSite, true).ServeHTTP(w, r)
	})
	return a.securityHeadersMW(a.recoverMW(a.logMW(a.portGuard(handler))))
}

func (a *App) adminHandler() http.Handler {
	mux := a.apiRoutes(true)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(strings.ToLower(path), "/api") {
			mux.ServeHTTP(w, r)
			return
		}
		// go 模式：管理控制台由服务端渲染（模板 + embed）
		if a.adminWebMode == "go" {
			switch {
			case path == "/" || path == "/login" || path == "/login.html":
				a.handleAdminLoginPage(w, r)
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
	return a.securityHeadersMW(a.recoverMW(a.logMW(a.authMiddleware(handler))))
}

func randomSecret(n int) string {
	return randomToken() + randomToken()[:max(0, n-32)]
}
