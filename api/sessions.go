package api

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
)

// A sign-in token is signed, so the server can check it without having
// stored it, and by the signature alone it is good until it expires. What
// ends one sooner is kept in the database: a signed-out token by its id
// (jti), and all of a person's tokens by the time before which none counts.
// Both are read with the person's row on every request, so ending a session
// takes effect on every server at once.

// errSessionEnded is a token whose signature and expiry are good, but which
// was signed out, or belongs to a person who is gone.
var errSessionEnded = errors.New("session ended")

func (us *UserStore) migrateSessions() error {
	// Errors when the column exists, on every start but the first.
	_, _ = us.db.Exec(`ALTER TABLE users ADD COLUMN sessions_valid_from BIGINT NOT NULL DEFAULT 0`)
	if _, err := us.db.Exec(`CREATE TABLE IF NOT EXISTS ended_sessions (
		jti TEXT PRIMARY KEY,
		expires_at BIGINT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create ended_sessions table: %w", err)
	}
	return nil
}

// stampSession gives claims the id and issue time that let the session be
// ended, unless they already have them. The time is to the millisecond, so
// a token made right after the person's others were ended is told apart.
func stampSession(claims jwt.MapClaims) {
	if _, ok := claims["jti"]; !ok {
		claims["jti"] = generateID()
	}
	if _, ok := claims["iat"]; !ok {
		claims["iat"] = float64(time.Now().UnixMilli()) / 1000
	}
}

// nextMilli is the first millisecond after this one. Ending sessions sets a
// person's sessions_valid_from to it, so that a token issued just before, in
// the same millisecond, is ended too.
func nextMilli() int64 { return time.Now().UnixMilli() + 1 }

// parseSession is ParseToken for a request: the token must also not have
// been ended. An error other than a refusal (errSessionUnavailable) is
// never read as a live session.
func (us *UserStore) parseSession(token string) (*jwt.MapClaims, error) {
	claims, err := ParseToken(token)
	if err != nil {
		return nil, err
	}
	sub, _ := (*claims)["sub"].(string)
	jti, _ := (*claims)["jti"].(string)
	// A token from before these claims existed has issue time 0: good until
	// it expires or the person's sessions are ended.
	iat, _ := (*claims)["iat"].(float64)

	var validFrom, ended int64
	err = us.db.QueryRow(us.q(`SELECT sessions_valid_from, (SELECT COUNT(*) FROM ended_sessions WHERE jti = ?)
		FROM users WHERE id = ?`), jti, sub).Scan(&validFrom, &ended)
	if err != nil {
		return nil, refusedOr(err, errSessionEnded)
	}
	if ended > 0 || int64(math.Round(iat*1000)) < validFrom {
		return nil, errSessionEnded
	}
	return claims, nil
}

// errSessionUnavailable is a session that could not be looked up. The
// request is refused, but as an outage: a 401 would sign the person out.
var errSessionUnavailable = errors.New("sessions unavailable")

// refusedOr is the error of a lookup that decides whether somebody may sign in:
// the refusal when there is no such row, and otherwise errSessionUnavailable.
func refusedOr(err, refusal error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return refusal
	}
	return fmt.Errorf("%w: %v", errSessionUnavailable, err)
}

// endSession ends the one session claims belong to.
func (us *UserStore) endSession(claims jwt.MapClaims) error {
	jti, _ := claims["jti"].(string)
	if jti == "" {
		return nil // from before tokens had ids; it runs out within a day
	}
	expiresAt := int64(math.MaxInt64) // no expiry: remembered for good
	if exp, ok := claims["exp"].(float64); ok {
		expiresAt = int64(exp)
	}
	// An expired token is refused for that, so its row has no more use.
	if _, err := us.db.Exec(us.q(`DELETE FROM ended_sessions WHERE expires_at < ?`), time.Now().Unix()); err != nil {
		return err
	}
	_, err := us.db.Exec(us.q(`INSERT INTO ended_sessions (jti, expires_at) VALUES (?, ?) ON CONFLICT (jti) DO NOTHING`), jti, expiresAt)
	return err
}

// EndSessions ends every session a person has. A token issued afterwards
// is good.
func (us *UserStore) EndSessions(userID string) error {
	res, err := us.db.Exec(us.q(`UPDATE users SET sessions_valid_from = ? WHERE id = ?`), nextMilli(), userID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return errors.New("user not found")
	}
	return nil
}

// sessionTokens are the sign-in tokens a request carries, in the header and
// in the cookie. They are the same one unless a client mixes them.
func sessionTokens(r *http.Request) []string {
	var tokens []string
	if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		tokens = append(tokens, bearer)
	}
	if cookie, err := r.Cookie("brokoli_session"); err == nil && (len(tokens) == 0 || cookie.Value != tokens[0]) {
		tokens = append(tokens, cookie.Value)
	}
	return tokens
}

// renewSession answers a new token in place of the request's own, for the
// person who just ended all of their sessions and is still here, or "" when
// the request did not come from a session: an API or agent token must not
// be turned into one. The new token has the same claims and runs out when
// the old one would have.
func renewSession(w http.ResponseWriter, r *http.Request, userID string) (string, error) {
	for _, token := range sessionTokens(r) {
		claims, err := ParseToken(token)
		if err != nil || (*claims)["sub"] != userID {
			continue
		}
		delete(*claims, "jti")
		// Not before the sessions_valid_from that ended the old one.
		(*claims)["iat"] = float64(nextMilli()) / 1000
		renewed, err := SignToken(*claims)
		if err == nil {
			SetSessionCookie(w, r, renewed)
		}
		return renewed, err
	}
	return "", nil
}

// addRenewedSession puts the caller's new session in answer. Failing to make
// one signs them out, which is no reason to fail what they asked for.
func addRenewedSession(w http.ResponseWriter, r *http.Request, userID string, answer map[string]string) {
	token, err := renewSession(w, r, userID)
	if err != nil {
		log.Printf("renew session: %v", err)
	} else if token != "" {
		answer["token"] = token
	}
}

// logoutHandler ends the caller's session.
func logoutHandler(us *UserStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ClearSessionCookie(w, r)
		var failed error
		for _, token := range sessionTokens(r) {
			claims, err := ParseToken(token)
			if err != nil {
				continue // no session to end
			}
			if err := us.endSession(*claims); err != nil {
				failed = err
			}
			// This route is served without authentication, so the audit
			// entry learns here whose session it was.
			r = r.WithContext(contextWithClaims(r.Context(), claims))
		}
		AuditLog(r, "auth.logout", "auth", "", nil, map[string]any{"success": failed == nil})
		if failed != nil {
			log.Printf("logout: %v", failed)
			writeError(w, http.StatusInternalServerError, "signed out in this browser, but the session could not be ended on the server")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

// endUserSessionsHandler serves POST /api/auth/users/{id}/end-sessions:
// sign a person out everywhere, for a lost laptop or a leaked token. People
// do it to themselves, and keep the session they ask from; an admin does it
// to whoever's password they may reset.
func endUserSessionsHandler(us *UserStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		claims, _ := r.Context().Value("claims").(*jwt.MapClaims)
		self := claims != nil && (*claims)["sub"] == id
		if !self && !mayAdministerUser(w, r, us, "end_sessions", id) {
			return
		}
		if err := us.EndSessions(id); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		AuditLog(r, "auth.sessions_ended", "auth", id, nil, nil)
		answer := map[string]string{"status": "sessions ended"}
		if self {
			addRenewedSession(w, r, id, answer)
		}
		writeJSON(w, http.StatusOK, answer)
	}
}

// mayAdministerUser reports whether the caller may reset the password or
// end the sessions of user id. When not, it has written the answer.
func mayAdministerUser(w http.ResponseWriter, r *http.Request, us *UserStore, action, id string) bool {
	claims, _ := r.Context().Value("claims").(*jwt.MapClaims)
	if claims == nil {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return false
	}
	role, _ := (*claims)["role"].(string)
	if role != "admin" && role != "superadmin" {
		AuditAuthzDenial(r, "authz.admin_denied", action, "", map[string]any{"reason": "admin_role_required"})
		writeError(w, http.StatusForbidden, "admin role required")
		return false
	}
	if role != "superadmin" {
		if msg := userAdminRefusal(r, us, id); msg != "" {
			AuditAuthzDenial(r, "authz.admin_denied", action, id, map[string]any{"reason": "target_refused"})
			writeError(w, http.StatusForbidden, msg)
			return false
		}
	}
	return true
}
