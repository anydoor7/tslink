package server

import (
	"net/http"
	"time"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/registry"
	"tailscale.com/client/tailscale/apitype"
)

var peopleExpiryFn = registry.ExpirePeople

// peopleMiddleware re-reads the atomic registry for each request; an accepted
// network share cannot bypass it. It deliberately does not cache WhoIs.
// now is captured by startNodeLocked before any handler goroutine exists.
//
// Every refusal is answered with the page the gateway gives for the same
// refusal (writeAccessDenial), under the visitor code the gateway uses, while
// the access log keeps this path's own reason (people, expired, acl).
//
// A service in caller-rules mode first passes the caller gate with a fresh
// WhoIs: a machine caller is decided by its rules alone, and a person goes on
// to the people decision with the same attestation.
func peopleMiddleware(callers *callerRuntime, path string, initial registry.Service, provide func() (*LocalClient, error), now func() time.Time) func(http.Handler) http.Handler {
	expire := peopleExpiryFn
	unavailable := func(err error, issues []registry.ServiceIssue) bool {
		if err != nil {
			return true
		}
		for _, issue := range issues {
			if issue.Name == initial.Name {
				return true
			}
		}
		return false
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reg, issues, err := registry.SharedPreflight(path)
			if unavailable(err, issues) {
				accessDeny(r, "people")
				writeAccessDenial(w, r, accessDenial{Visitor: "registry_unavailable", App: initial.Name})
				return
			}
			svc := initial
			for _, current := range reg.Services {
				if current.Name == initial.Name {
					svc = current
					break
				}
			}
			// who is the request's one fresh WhoIs once a decision needs it.
			var who *apitype.WhoIsResponse
			identify := func() bool {
				if cached, ok := admissionWhois(r.Context()); ok {
					if cached.UserProfile == nil {
						accessDeny(r, "people")
						writeAccessDenial(w, r, accessDenial{Visitor: "whois_failed", App: svc.Name})
						return false
					}
					who = cached
					return true
				}
				lc, err := provide()
				if err == nil && lc != nil {
					who, err = lc.WhoIs(r.Context(), r.RemoteAddr)
				}
				if err != nil && accessGoneBeforeDecision(r) {
					return false
				}
				if err != nil || lc == nil || who == nil || who.UserProfile == nil {
					accessDeny(r, "people")
					writeAccessDenial(w, r, accessDenial{Visitor: "whois_failed", App: svc.Name})
					return false
				}
				callers.trackAttestation(r.Context(), newAttestation(who, now()))
				return true
			}
			if svc.CallerMode == callerpolicy.CallerModeRules {
				if !identify() {
					return
				}
				result, ok := callers.gate(w, r, callerGateInput{path: path, svc: svc, who: who, now: now(), reread: func() (registry.Service, bool) {
					reg, issues, err := registry.SharedPreflight(path)
					if unavailable(err, issues) {
						return registry.Service{}, false
					}
					for _, current := range reg.Services {
						if current.Name == svc.Name {
							return current, true
						}
					}
					return registry.Service{}, false
				}})
				if !ok {
					return
				}
				defer result.done()
				r = result.r
				if result.machine {
					next.ServeHTTP(w, r)
					return
				}
			}
			if len(reg.People) == 0 && !svc.PeopleScoped && reg.Portal == nil {
				if len(svc.AllowedUsers) == 0 {
					next.ServeHTTP(w, r)
					return
				}
				if who == nil {
					lc, _ := provide()
					ACLMiddleware(svc.AllowedUsers, lc)(next).ServeHTTP(w, r)
					return
				}
				// Rules mode already attested this person; the legacy list
				// decides with that identity instead of a second WhoIs.
				accessAttest(r, who, matchedLegacy(who.UserProfile.LoginName, nil, svc.AllowedUsers))
				if !isAllowed(who.UserProfile.LoginName, nil, svc.AllowedUsers) {
					accessDeny(r, "acl")
					writeAccessDenial(w, r, accessDenial{Visitor: "no_grant"})
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			t := now()
			needsLatch := false
			for _, p := range reg.People {
				for _, g := range p.Grants {
					if !g.Expired && g.ExpiresAt != nil && !t.Before(*g.ExpiresAt) {
						needsLatch = true
					}
				}
			}
			if needsLatch {
				if _, err := expire(path, t); err != nil {
					accessDeny(r, "people")
					writeAccessDenial(w, r, accessDenial{Visitor: "registry_unavailable", App: svc.Name})
					return
				}
				// Re-read after taking the mutation lock: another process could
				// have removed or changed the person while we were waiting.
				reg, issues, err = registry.SharedPreflight(path)
				if unavailable(err, issues) {
					accessDeny(r, "people")
					writeAccessDenial(w, r, accessDenial{Visitor: "registry_unavailable", App: svc.Name})
					return
				}
			}
			if who == nil && !identify() {
				return
			}
			var tags []string
			if who.Node != nil {
				tags = who.Node.Tags
			}
			_, authoritative := registry.PeopleAccessAt(reg, svc, who.UserProfile.LoginName, tags, t)
			decision := AppAccessDecisionAt(reg, svc, who.UserProfile.LoginName, tags, t)
			var grant *accesslog.Grant
			reason := "people"
			if authoritative {
				grant, reason = personDecision(reg, svc, who.UserProfile.LoginName, tags, t)
			} else {
				grant = matchedLegacy(who.UserProfile.LoginName, tags, svc.AllowedUsers)
				reason = "acl"
			}
			accessAttest(r, who, grant)
			if !decision.Allowed {
				accessDeny(r, reason)
				// A requestable app is named only to a caller who may request it.
				_, canRequest := requestVisitor(reg, who)
				writeAccessDenial(w, r, accessDenial{
					Visitor:     gatewayDecisionReason(reg, svc, who, t, false),
					App:         svc.Name,
					Visible:     decision.DirectoryVisible,
					Requestable: svc.Requestable && canRequest,
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
