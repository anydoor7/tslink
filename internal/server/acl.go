package server

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/anydoor7/tslink/internal/registry"
	"tailscale.com/client/tailscale/apitype"
)

// isAllowed checks whether a caller (identified by login and node tags)
// matches any entry in the allowedUsers list.
// If allowedUsers is empty, all callers are allowed (no restriction).
func isAllowed(login string, nodeTags []string, allowedUsers []string) bool {
	return registry.LegacyAccessAllowed(login, nodeTags, allowedUsers)
}

// ACLMiddleware returns an HTTP middleware that enforces access control.
// allowedUsers is a list of email addresses and/or "tag:xxx" entries.
// If allowedUsers is empty, all requests are allowed.
// It uses the Tailscale LocalClient WhoIs to identify the caller. A refusal is
// answered like any other app refusal (writeAccessDenial); the legacy list has
// no gateway counterpart, so it names no app and links to no dashboard.
func ACLMiddleware(allowedUsers []string, localClient *LocalClient) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(allowedUsers) == 0 {
				next.ServeHTTP(w, r)
				return
			}

			var whois *apitype.WhoIsResponse
			var err error
			if cached, ok := admissionWhois(r.Context()); ok {
				whois = cached
			} else {
				if localClient == nil {
					slog.Warn("acl: no local client available")
					accessDeny(r, "acl")
					writeAccessDenial(w, r, accessDenial{Visitor: "whois_failed"})
					return
				}
				whois, err = localClient.WhoIs(r.Context(), r.RemoteAddr)
			}
			if err != nil && accessGoneBeforeDecision(r) {
				return
			}
			if err != nil {
				slog.Warn("acl: failed to identify caller", "error", err)
				accessDeny(r, "acl")
				writeAccessDenial(w, r, accessDenial{Visitor: "whois_failed"})
				return
			}
			if whois == nil || whois.UserProfile == nil {
				slog.Warn("acl: caller identity missing user profile")
				accessDeny(r, "acl")
				writeAccessDenial(w, r, accessDenial{Visitor: "whois_failed"})
				return
			}

			login := whois.UserProfile.LoginName
			var nodeTags []string
			if whois.Node != nil {
				nodeTags = whois.Node.Tags
			}

			accessAttest(r, whois, matchedLegacy(login, nodeTags, allowedUsers))
			if !isAllowed(login, nodeTags, allowedUsers) {
				slog.Info("acl: access denied", "login", login)
				accessDeny(r, "acl")
				writeAccessDenial(w, r, accessDenial{Visitor: "no_grant"})
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func writeAccessDenied(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	json.NewEncoder(w).Encode(map[string]string{
		"error": msg,
	})
}
