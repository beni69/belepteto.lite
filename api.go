package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
)

// The JSON API under /api/v1 is documented in docs/api.md and docs/openapi.yaml.
// It accepts bearer credentials only, never the web session cookie, so a page on
// another site cannot use a visitor's web session.

//go:embed docs/openapi.yaml
var openAPISpec []byte

const (
	apiBasePath           = "/api/v1"
	apiAllowedOriginsEnv  = "BELEPTETO_API_ALLOWED_ORIGINS"
	maxAPIBodyBytes       = 64 << 10
	defaultAPIPageSize    = 20
	maxAPIPageSize        = 100
	maxAPIPage            = 1_000_000
	apiDoorOpenAttempts   = 10
	apiDoorOpenWindow     = time.Minute
	apiClientDoorOpens    = 60 // per API client in the same window
	apiPrincipalCtxKey    = ctxKey("api-principal")
	apiUnauthorizedReason = "a valid bearer credential is required"
)

// apiPrincipal is who a request acts as: a user with a personal token, or an API
// client. Exactly one of user and client is set.
type apiPrincipal struct {
	user   *User
	token  *APIToken
	client *APIClient
}

func principalFrom(r *http.Request) apiPrincipal {
	p, _ := r.Context().Value(apiPrincipalCtxKey).(apiPrincipal)
	return p
}

func (s *server) mountAPI(r chi.Router) {
	r.Use(s.apiCORS)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		})
	})
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotFound, "not_found", "there is no such endpoint")
	})
	r.MethodNotAllowed(handleAPIMethodNotAllowed)

	r.Get("/openapi.yaml", handleOpenAPISpec)
	r.Get("/instance", s.handleAPIInstance)
	r.Post("/auth/token", s.handleAPITokenCreate)

	// Access snapshots from one trusted system. They use the instance-wide
	// EXTERNAL_API_ACCESS_TOKEN, which is not accepted anywhere else.
	r.Group(func(r chi.Router) {
		r.Use(s.requireAPIAdvanced, s.RequireExternalAPIToken)
		r.Put("/access-grant-sets", s.handleExternalAccessGrantSetPut)
		r.Get("/access-grant-sets", s.handleExternalAccessGrantSetGet)
	})

	// The signed-in user's own account.
	r.Group(func(r chi.Router) {
		r.Use(s.requireAPIAuth, requireAPIUser)
		r.Delete("/auth/token", s.handleAPISignOut)
		r.Get("/me", s.handleAPIMe)
		r.Put("/me/password", s.handleAPIPasswordChange)
		r.Get("/me/tokens", s.handleAPIMyTokens)
		r.Delete("/me/tokens/{id}", s.handleAPIMyTokenDelete)
		r.Post("/me/sessions/revoke-others", s.handleAPIRevokeOtherSessions)
		r.Get("/me/door", s.handleAPIDoorStatus)
		r.Post("/me/door/open", s.handleAPIDoorOpen)
		r.Get("/me/cards", s.handleAPIMyCards)
		r.Get("/me/pairing", s.handleAPIMyPairingStatus)
		r.Post("/me/pairing", s.handleAPIMyPairingStart)

		canLabel := s.requireAPICardPermission(func(p CardPermissions) bool { return p.Label })
		canRemove := s.requireAPICardPermission(func(p CardPermissions) bool { return p.Remove })
		r.With(canLabel).Patch("/me/cards/{cardID}", s.handleAPICardRelabel)
		r.With(canRemove).Delete("/me/cards/{cardID}", s.handleAPICardDelete)
		r.With(canRemove).Post("/me/cards/{cardID}/suspend", s.handleAPICardSuspend)
		r.With(canRemove).Post("/me/cards/{cardID}/reactivate", s.handleAPICardReactivate)
	})

	// Administration, for administrators and API clients with the given scope.
	r.Group(func(r chi.Router) {
		r.Use(s.requireAPIAuth)
		scoped := func(scope string) chi.Router { return r.With(requireAPIAdmin(scope)) }

		scoped(scopePeopleRead).Get("/users", s.handleAPIUsers)
		scoped(scopePeopleRead).Get("/users/{id}", s.handleAPIUser)
		scoped(scopePeopleWrite).Post("/users", s.handleAPIUserCreate)
		scoped(scopePeopleWrite).Post("/users/{id}/activate", s.handleAPIUserActivate)
		scoped(scopePeopleWrite).Post("/users/{id}/deactivate", s.handleAPIUserDeactivate)
		// No scope covers the admin role, so only administrators can change it.
		r.With(requireAPIAdminUser).Put("/users/{id}/admin", s.handleAPIUserAdmin)

		scoped(scopeDoorOpen).Get("/users/{id}/door", s.handleAPIUserDoorStatus)
		r.With(requireAPIAdmin(scopeDoorOpen), requireAPIClient).Post("/users/{id}/door/open", s.handleAPIUserDoorOpen)

		scoped(scopeCardsRead).Get("/users/{id}/cards", s.handleAPIUserCards)
		scoped(scopeCardsRead).Get("/users/{id}/pairing", s.handleAPIUserPairingStatus)
		scoped(scopeCardsWrite).Post("/users/{id}/pairing", s.handleAPIUserPairingStart)
		scoped(scopeCardsWrite).Patch("/users/{id}/cards/{cardID}", s.handleAPICardRelabel)
		scoped(scopeCardsWrite).Delete("/users/{id}/cards/{cardID}", s.handleAPICardDelete)
		scoped(scopeCardsWrite).Post("/users/{id}/cards/{cardID}/suspend", s.handleAPICardSuspend)
		scoped(scopeCardsWrite).Post("/users/{id}/cards/{cardID}/reactivate", s.handleAPICardReactivate)

		scoped(scopeCardPolicyRead).Get("/card-policy", s.handleAPICardPolicy)
		scoped(scopeCardPolicyWrite).Put("/card-policy", s.handleAPICardPolicyPut)
		scoped(scopeCardPolicyRead).Get("/users/{id}/card-permissions", s.handleAPIUserCardPermissions)
		scoped(scopeCardPolicyWrite).Put("/users/{id}/card-permissions", s.handleAPIUserCardPermissionsPut)

		scoped(scopeLogsRead).Get("/logs/entries", s.handleAPIEntryLog)
		scoped(scopeLogsRead).Get("/logs/entries.csv", s.handleAPIEntryExport)
		scoped(scopeLogsRead).Get("/logs/card-reads", s.handleAPICardReadLog)
		scoped(scopeLogsRead).Get("/logs/card-reads.csv", s.handleAPICardReadExport)

		r.Group(func(r chi.Router) {
			r.Use(requireAPIAdminUser)
			r.Get("/api-clients", s.handleAPIClients)
			r.Post("/api-clients", s.handleAPIClientCreate)
			r.Delete("/api-clients/{id}", s.handleAPIClientDelete)
		})

		// Time-limited access exists in advanced mode only.
		r.Group(func(r chi.Router) {
			r.Use(s.requireAPIAdvanced)
			read := r.With(requireAPIAdmin(scopeAccessRead))
			write := r.With(requireAPIAdmin(scopeAccessWrite))
			write.Put("/users/{id}/access", s.handleAPIUserAccess)
			read.Get("/access-grants", s.handleAPIAccessGrants)
			write.Post("/access-grants", s.handleAPIAccessGrantCreate)
			write.Delete("/access-grants/{id}", s.handleAPIAccessGrantRevoke)
			read.Get("/recurring-schedules", s.handleAPIRecurringSchedules)
			write.Post("/recurring-schedules", s.handleAPIRecurringScheduleCreate)
			write.Delete("/recurring-schedules/{id}", s.handleAPIRecurringScheduleRevoke)
		})
	})
}

func handleAPIMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	if routes := chi.RouteContext(r.Context()).Routes; routes != nil {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if routes.Match(chi.NewRouteContext(), method, r.URL.Path) {
				w.Header().Add("Allow", method)
			}
		}
	}
	writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "this endpoint does not support the method")
}

func handleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	_, _ = w.Write(openAPISpec)
}

// handleAPIInstance is public because the login page shows the same facts.
func (s *server) handleAPIInstance(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":       s.build.Version,
		"advanced_mode": s.advanced,
		"sso_enabled":   s.sso != nil,
	})
}

// parseAPIOrigins reads the comma-separated origins whose pages may call the
// API. There is deliberately no wildcard.
func parseAPIOrigins(value string) ([]string, error) {
	var origins []string
	for _, raw := range strings.Split(value, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := parsePublicURL(raw, apiAllowedOriginsEnv)
		if err != nil {
			return nil, err
		}
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || strings.Contains(u.Host, "*") {
			return nil, fmt.Errorf("%s must list exact origins such as https://app.example.com, got %q", apiAllowedOriginsEnv, raw)
		}
		origins = append(origins, origin(u))
	}
	return origins, nil
}

// apiCORS lets pages on the configured origins call the API. Browsers never get
// permission to send cookies along.
func (s *server) apiCORS(next http.Handler) http.Handler {
	if len(s.apiOrigins) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Add("Vary", "Origin")
		requested := r.Header.Get("Origin")
		u, err := url.Parse(requested)
		if requested == "" || err != nil || !slices.Contains(s.apiOrigins, origin(u)) {
			next.ServeHTTP(w, r)
			return
		}
		header.Set("Access-Control-Allow-Origin", requested)
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
			header.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			header.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		header.Set("Access-Control-Expose-Headers", "Content-Disposition, Retry-After")
		next.ServeHTTP(w, r)
	})
}

func (s *server) requireAPIAdvanced(next http.Handler) http.Handler {
	if s.advanced {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.apiFail(w, r, ErrAdvancedOnly)
	})
}

// requireAPIAuth identifies the user or API client behind the bearer credential.
// Both are looked up on every request, so revoking a credential or deactivating
// its user applies at once.
func (s *server) requireAPIAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, secret, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		secret = strings.TrimSpace(secret)

		var principal apiPrincipal
		err := ErrNotFound
		if strings.EqualFold(scheme, "Bearer") {
			switch {
			case strings.HasPrefix(secret, apiTokenPrefix):
				principal.token, principal.user, err = s.store.APITokenUser(secret)
			case strings.HasPrefix(secret, apiClientPrefix):
				principal.client, err = s.store.APIClientBySecret(secret)
			}
		}
		if errors.Is(err, ErrNotFound) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", apiUnauthorizedReason)
			return
		}
		if err != nil {
			s.apiFail(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), apiPrincipalCtxKey, principal)))
	})
}

// requireAPIUser refuses API clients, which are not a person.
func requireAPIUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if principalFrom(r).user == nil {
			writeAPIError(w, http.StatusForbidden, "user_required", "API clients cannot do this; use a user's token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAPIAdmin allows administrators and API clients with the scope.
func requireAPIAdmin(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		adminOnly := requireAPIAdminUser(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			client := principalFrom(r).client
			if client == nil {
				adminOnly.ServeHTTP(w, r)
				return
			}
			if !client.HasScope(scope) {
				writeInsufficientScope(w, scope)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func writeInsufficientScope(w http.ResponseWriter, scope string) {
	writeAPIError(w, http.StatusForbidden, "insufficient_scope", "this API client needs the scope "+scope)
}

// requireAPIClient refuses administrators where acting for someone else would
// leave a log that does not show who really did it.
func requireAPIClient(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if principalFrom(r).client == nil {
			writeAPIError(w, http.StatusForbidden, "client_required", "only API clients can do this; open the door for yourself with /me/door/open")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAPIAdminUser allows administrators and no API clients.
func requireAPIAdminUser(next http.Handler) http.Handler {
	return requireAPIUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !principalFrom(r).user.Admin {
			writeAPIError(w, http.StatusForbidden, "admin_required", "only administrators can do this")
			return
		}
		next.ServeHTTP(w, r)
	}))
}

func (s *server) requireAPICardPermission(allowed func(CardPermissions) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			policy, err := s.store.CardPolicy()
			if err != nil {
				s.apiFail(w, r, err)
				return
			}
			if !allowed(policy.PermissionsFor(principalFrom(r).user)) {
				writeAPIError(w, http.StatusForbidden, "card_permission_denied", "an administrator has turned this off for your account")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// apiErrors maps the errors of actions and the store to responses. An empty
// message uses the error's own text.
var apiErrors = []struct {
	err     error
	status  int
	code    string
	message string
}{
	{ErrNotFound, http.StatusNotFound, "not_found", "not found"},
	{ErrDuplicate, http.StatusConflict, "email_taken", "a user with that email already exists"},
	{ErrMissingField, http.StatusBadRequest, "invalid_request", ""},
	{bcrypt.ErrPasswordTooLong, http.StatusBadRequest, "password_too_long", "the password must be at most 72 bytes"},
	{ErrWrongPassword, http.StatusForbidden, "wrong_password", ""},
	{ErrOwnDeactivation, http.StatusConflict, "own_account", ""},
	{ErrOwnAdminRole, http.StatusConflict, "own_account", ""},
	{ErrLastAdmin, http.StatusConflict, "last_admin", ""},
	{ErrAdminAccount, http.StatusForbidden, "admin_account", ""},
	{ErrPasswordNotAllowed, http.StatusForbidden, "password_not_allowed", ""},
	{ErrAdvancedOnly, http.StatusNotFound, "advanced_mode_required", ""},
	{ErrDoorAccessDenied, http.StatusForbidden, "access_denied", "door access is not active; no open request was sent"},
	{ErrControllerOffline, http.StatusServiceUnavailable, "controller_offline", "the door controller is offline; no open request was sent"},
	{ErrCardSuspendedByAdmin, http.StatusForbidden, "card_suspended_by_admin", ""},
	{ErrCardLimitReached, http.StatusConflict, "card_limit_reached", "this account has reached its active card limit"},
	{ErrCardPairingDisabled, http.StatusForbidden, "card_permission_denied", "an administrator has turned this off for your account"},
	{ErrPairingBusy, http.StatusConflict, "pairing_busy", ""},
	{ErrInactiveUser, http.StatusConflict, "inactive_user", ""},
	{ErrInvalidWindow, http.StatusBadRequest, "invalid_time_window", "the end time must be later than the start time"},
	{ErrInvalidRecurringAccessSchedule, http.StatusBadRequest, "invalid_recurring_schedule", ""},
	{ErrInvalidCredentialName, http.StatusBadRequest, "invalid_request", ""},
	{ErrInvalidExpiry, http.StatusBadRequest, "invalid_request", ""},
	{ErrInvalidScope, http.StatusBadRequest, "invalid_scope", ""},
}

func (s *server) apiFail(w http.ResponseWriter, r *http.Request, err error) {
	for _, known := range apiErrors {
		if errors.Is(err, known.err) {
			message := known.message
			if message == "" {
				message = err.Error()
			}
			writeAPIError(w, known.status, known.code, message)
			return
		}
	}
	s.logger.Error("API request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal error")
}

func writeInvalidRequest(w http.ResponseWriter, message string) {
	writeAPIError(w, http.StatusBadRequest, "invalid_request", message)
}

// limitAPI uses up one attempt, or answers with 429 if there are none left.
func limitAPI(w http.ResponseWriter, limiter *rateLimiter, key string) bool {
	wait, ok := limiter.take(key, time.Now())
	if !ok {
		setRetryAfter(w, wait)
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "too many attempts; try again later")
	}
	return ok
}

// decodeAPIBody reads the JSON body into dst or answers with the error.
func decodeAPIBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	err := decodeJSONBody(w, r, dst, maxAPIBodyBytes)
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "the request body is too large")
	} else {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
	}
	return false
}

// apiID reads a numeric path parameter or answers with the error.
func apiID(w http.ResponseWriter, r *http.Request, name string) (uint, bool) {
	id, err := parseID(chi.URLParam(r, name))
	if err != nil {
		writeInvalidRequest(w, "the ID in the path must be a positive whole number")
		return 0, false
	}
	return id, true
}

func parseID(value string) (uint, error) {
	id, err := strconv.ParseUint(value, 10, strconv.IntSize-1)
	if err == nil && id == 0 {
		err = strconv.ErrRange
	}
	return uint(id), err
}

// apiQuery returns the query parameters. Unknown and repeated ones are errors: a
// misspelled filter must not silently return more than was asked for.
func apiQuery(w http.ResponseWriter, r *http.Request, allowed ...string) (url.Values, bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeInvalidRequest(w, "the query string is malformed")
		return nil, false
	}
	for name, values := range query {
		if !slices.Contains(allowed, name) {
			writeInvalidRequest(w, fmt.Sprintf("unknown query parameter %q", name))
			return nil, false
		}
		if len(values) > 1 {
			writeInvalidRequest(w, fmt.Sprintf("query parameter %q is repeated", name))
			return nil, false
		}
	}
	return query, true
}

type apiPage struct {
	number, size int
}

func (p apiPage) offset() int { return (p.number - 1) * p.size }

func apiPageFrom(w http.ResponseWriter, query url.Values) (apiPage, bool) {
	page := apiPage{number: 1, size: defaultAPIPageSize}
	for _, param := range []struct {
		name   string
		max    int
		target *int
	}{{"page", maxAPIPage, &page.number}, {"per_page", maxAPIPageSize, &page.size}} {
		if !query.Has(param.name) {
			continue
		}
		value, err := strconv.Atoi(query.Get(param.name))
		if err != nil || value < 1 || value > param.max {
			writeInvalidRequest(w, fmt.Sprintf("%s must be between 1 and %d", param.name, param.max))
			return apiPage{}, false
		}
		*param.target = value
	}
	return page, true
}

type apiPagedList[T any] struct {
	Items   []T   `json:"items"`
	Page    int   `json:"page"`
	PerPage int   `json:"per_page"`
	Total   int64 `json:"total"`
}

func writeAPIPage[Row, T any](w http.ResponseWriter, rows []Row, total int64, page apiPage, present func(Row) T) {
	writeJSON(w, http.StatusOK, apiPagedList[T]{
		Items: presentAll(rows, present), Page: page.number, PerPage: page.size, Total: total,
	})
}

// presentAll never returns nil, so that an empty list is [] in JSON.
func presentAll[Row, T any](rows []Row, present func(Row) T) []T {
	items := make([]T, 0, len(rows))
	for _, row := range rows {
		items = append(items, present(row))
	}
	return items
}

// slicePage cuts one page out of a complete list.
func slicePage[T any](rows []T, page apiPage) []T {
	start := min(page.offset(), len(rows))
	return rows[start:min(start+page.size, len(rows))]
}

func utcPointer(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}
