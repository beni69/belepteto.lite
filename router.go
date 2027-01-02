package main

import (
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"git.sch.bme.hu/vben/belepteto.lite/frontend"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type server struct {
	logger           *slog.Logger
	tmpl             *Templates
	store            *Store
	access           *AccessService
	dbsync           *DBSync
	externalAPIToken string
	sso              *oidcAuthenticator
	advanced         bool
	build            buildView
	apiOrigins       []string

	// By user ID, except for unknownSignIns, which is by hashed email, and
	// clientLimiter, which is by API client ID. The web UI and the API share the
	// password limiters, so that using both does not give more guesses.
	signInLimiter         *rateLimiter
	unknownSignIns        *rateLimiter
	passwordChangeLimiter *rateLimiter
	doorLimiter           *rateLimiter
	clientLimiter         *rateLimiter
}

// newRouter builds the HTTP handler. metrics may be nil to not serve metrics.
func newRouter(logger *slog.Logger, tmpl *Templates, store *Store, access *AccessService, dbsync *DBSync, externalAPIToken string, sso *oidcAuthenticator, advanced bool, metrics http.Handler, apiOrigins ...string) http.Handler {
	s := &server{
		logger:           logger,
		tmpl:             tmpl,
		store:            store,
		access:           access,
		dbsync:           dbsync,
		externalAPIToken: externalAPIToken,
		sso:              sso,
		advanced:         advanced,
		build:            buildViewFor(currentBuildIdentity()),
		apiOrigins:       apiOrigins,

		signInLimiter:         newRateLimiter(passwordAttempts, passwordWindow),
		unknownSignIns:        newRateLimiter(passwordAttempts, passwordWindow),
		passwordChangeLimiter: newRateLimiter(passwordAttempts, passwordWindow),
		doorLimiter:           newRateLimiter(apiDoorOpenAttempts, apiDoorOpenWindow),
		clientLimiter:         newRateLimiter(apiClientDoorOpens, apiDoorOpenWindow),
	}

	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(requestLogger(logger))

	r.Get("/healthz", handleHealthz)
	r.Get("/manifest.webmanifest", handleManifest)
	if metrics != nil {
		r.Method(http.MethodGet, metricsPath, metrics)
	}

	r.Route(apiBasePath, s.mountAPI)

	staticFS, _ := fs.Sub(frontend.FS, "static")
	r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// Public auth routes.
	r.Get("/login", s.handleLoginPage)
	r.Post("/login", s.handleLoginSubmit)
	r.Post("/logout", s.handleLogout)
	if s.sso != nil {
		r.Get("/sso/login", s.handleOIDCLogin)
		r.Get(s.sso.callbackPath, s.handleOIDCCallback)
	}

	// Authenticated pages.
	r.Group(func(r chi.Router) {
		r.Use(s.RequireAuth)
		r.Get("/", s.handleHome)
		r.Get("/htmx/door-open-control", s.handleDoorOpenControl)
		r.Post("/htmx/door/open", s.handleDoorOpen)

		r.Get("/htmx/cards", s.handleCardList)
		r.Post("/htmx/cards/pair", s.handleCardPairStart)
		r.Get("/htmx/cards/pair/status", s.handleCardPairStatus)
		// Suspending belongs to removal: both take a card out of use.
		canRemove := s.RequireCardPermission(func(p CardPermissions) bool { return p.Remove })
		canLabel := s.RequireCardPermission(func(p CardPermissions) bool { return p.Label })
		r.With(canRemove).Delete("/htmx/cards/{id}", s.handleCardDelete)
		r.With(canLabel).Post("/htmx/cards/{id}/relabel", s.handleCardRelabel)
		r.With(canRemove).Post("/htmx/cards/{id}/suspend", s.handleCardSuspend)
		r.With(canRemove).Post("/htmx/cards/{id}/reactivate", s.handleCardReactivate)
		r.Post("/htmx/account/password", s.handlePasswordChange)
		r.Post("/htmx/account/sessions/revoke-others", s.handleRevokeOtherSessions)
		r.Get("/htmx/account/tokens", s.handleTokenList)
		r.Post("/htmx/account/tokens", s.handleTokenCreate)
		r.Delete("/htmx/account/tokens/{id}", s.handleTokenDelete)

		r.Group(func(r chi.Router) {
			r.Use(s.RequireAdmin)
			r.Get("/admin", s.handleAdmin)

			r.Get("/htmx/admin/users", s.handleAdminUserList)
			r.Post("/htmx/admin/users", s.handleAdminUserCreate)
			r.Post("/htmx/admin/users/{id}/activate", s.handleAdminUserActivate)
			r.Post("/htmx/admin/users/{id}/deactivate", s.handleAdminUserDeactivate)
			r.Post("/htmx/admin/users/{id}/admin", s.handleAdminUserSetAdmin)
			r.Post("/htmx/admin/users/{id}/pair", s.handleAdminUserPairStart)
			r.Get("/htmx/admin/users/{id}/pair/status", s.handleAdminUserPairStatus)
			r.Post("/htmx/admin/card-policy", s.handleAdminCardPolicy)
			r.Post("/htmx/admin/users/{userID}/card-permissions", s.handleAdminUserCardPermissions)
			r.Get("/htmx/admin/users/{userID}/cards", s.handleAdminUserCards)
			r.Post("/htmx/admin/users/{userID}/cards/{cardID}/relabel", s.handleAdminCardRelabel)
			r.Delete("/htmx/admin/users/{userID}/cards/{cardID}", s.handleAdminCardDelete)
			r.Post("/htmx/admin/users/{userID}/cards/{cardID}/suspend", s.handleAdminCardSuspend)
			r.Post("/htmx/admin/users/{userID}/cards/{cardID}/reactivate", s.handleAdminCardReactivate)

			r.Get("/htmx/admin/logs/entries", s.handleAdminEntryLog)
			r.Get("/htmx/admin/logs/cardreads", s.handleAdminCardReadLog)
			r.Get("/admin/logs/entries.csv", s.handleAdminEntryExport)
			r.Get("/admin/logs/cardreads.csv", s.handleAdminCardReadExport)

			// Time-limited access. Leaving these routes out of simple mode is
			// what keeps every user permanently allowed there.
			if s.advanced {
				r.Post("/htmx/admin/users/{id}/scheduled-access", s.handleAdminUserScheduledAccess)
				r.Post("/htmx/admin/users/{id}/permanent-access", s.handleAdminUserPermanentAccess)

				r.Get("/htmx/admin/access-grant-users", s.handleAdminAccessGrantUsers)
				r.Get("/htmx/admin/access-grants", s.handleAdminAccessGrantList)
				r.Post("/htmx/admin/access-grants", s.handleAdminAccessGrantCreate)
				r.Post("/htmx/admin/access-grants/{id}/revoke", s.handleAdminAccessGrantRevoke)

				r.Get("/htmx/admin/recurring-schedules", s.handleAdminRecurringScheduleList)
				r.Post("/htmx/admin/recurring-schedules", s.handleAdminRecurringScheduleCreate)
				r.Post("/htmx/admin/recurring-schedules/{id}/revoke", s.handleAdminRecurringScheduleRevoke)
			}
		})
	})

	return r
}

func (s *server) handleHome(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	canOpenDoor := s.canOpenDoorForPage(u)
	policy, err := s.store.CardPolicy()
	if err != nil {
		s.logger.Error("load card policy for home page", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, http.StatusOK, "home", map[string]any{
		"IsAdmin":     u.Admin,
		"Account":     accountViewForUser(u),
		"CanOpenDoor": canOpenDoor,
		"CanPair":     policy.PermissionsFor(u).Pair,
	})
}

func (s *server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	users, err := s.store.ListUsers()
	if err != nil {
		s.logger.Error("list users for admin page", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	policy, err := s.store.CardPolicy()
	if err != nil {
		s.logger.Error("load card policy for admin page", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, http.StatusOK, "admin", map[string]any{
		"IsAdmin":     u.Admin,
		"CanOpenDoor": s.canOpenDoorForPage(u),
		"Users":       users,
		"CardPolicy":  policy,
	})
}

func (s *server) canOpenDoorForPage(user *User) bool {
	allowed, err := s.access.CanOpenDoor(user.ID)
	if err != nil {
		s.logger.Error("check door access for page", "user", user.ID, "err", err)
		return false
	}
	return allowed
}

func (s *server) render(w http.ResponseWriter, status int, name string, data map[string]any) {
	data["Build"] = s.build
	data["Advanced"] = s.advanced
	if err := s.tmpl.Page(w, status, name, data); err != nil {
		s.logger.Error("render page", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func handleManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	http.ServeFileFS(w, r, frontend.FS, "static/manifest.webmanifest")
}

func requestLogger(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			start := time.Now()

			next.ServeHTTP(ww, r)

			// Successful scrapes come every few seconds and would fill the log.
			level := slog.LevelInfo
			if r.URL.Path == metricsPath && ww.Status() == http.StatusOK {
				level = slog.LevelDebug
			}
			logger.Log(r.Context(), level, "http request",
				"method", r.Method,
				"path", r.URL.Path,
				"status", ww.Status(),
				"bytes", ww.BytesWritten(),
				"duration", time.Since(start).String(),
				"request_id", middleware.GetReqID(r.Context()),
			)
		})
	}
}
