package secretstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Infisical reads secrets from Infisical, in its cloud or self-hosted, over
// its HTTP API: a login, a read, and a token revoke. Like Vault, it does not
// import the vendor's client for that.
//
// Settings:
//
//	address      the server, https://us.infisical.com or https://eu.infisical.com,
//	             or your own (http only for loopback)
//	project_id   the project holding the secrets
//	environment  the environment's slug, such as prod
//
// Auth settings:
//
//	client_id    the machine identity's client id, for token (Universal Auth);
//	             the store's credential is its client secret
//	identity_id  the machine identity, for oidc (OIDC Auth) and ambient
//	             (Kubernetes Auth)
//	audience     the OIDC audience the JWT is minted for, default "infisical"
//
// A secret is one value (ShapeString) in a folder, so the last segment of a
// reference is its name: secret://infisical/warehouse/PASSWORD reads
// PASSWORD in the folder /warehouse.
func Infisical() Provider { return infisicalProvider{} }

type infisicalProvider struct{}

const infisicalExample = "https://us.infisical.com, https://eu.infisical.com, or your own server"

func (infisicalProvider) Name() string { return "infisical" }
func (infisicalProvider) Shape() Shape { return ShapeString }
func (infisicalProvider) AuthMethods() []AuthMethod {
	return []AuthMethod{AuthAmbient, AuthOIDC, AuthToken}
}

func (infisicalProvider) ValidateSettings(s Settings, auth AuthMethod, a Settings) error {
	if _, err := serverAddress(s["address"], infisicalExample); err != nil {
		return err
	}
	if strings.TrimSpace(s["project_id"]) == "" {
		return errors.New("settings.project_id is required: the project's ID, from its settings page")
	}
	if strings.TrimSpace(s["environment"]) == "" {
		return errors.New("settings.environment is required: the environment's slug, such as prod")
	}
	required, what := "identity_id", "the machine identity to log in as"
	if auth == AuthToken {
		required, what = "client_id", "the machine identity's client ID; the store's credential is its client secret"
	}
	if strings.TrimSpace(a[required]) == "" {
		return fmt.Errorf("auth_settings.%s is required for auth_method %q: %s", required, auth, what)
	}
	return nil
}

func (infisicalProvider) Audience(_ Settings, a Settings) string {
	if aud := strings.TrimSpace(a["audience"]); aud != "" {
		return aud
	}
	return "infisical"
}

func (p infisicalProvider) Open(ctx context.Context, s Settings, id Identity) (Store, error) {
	// Checked again because a stored row is not proof that they were
	// checked on save.
	if err := p.ValidateSettings(s, id.Method, id.Settings); err != nil {
		return nil, fmt.Errorf("infisical: %w", err)
	}
	addr, err := serverAddress(s["address"], infisicalExample)
	if err != nil {
		return nil, err
	}
	c := &infisicalClient{
		http:        sameHostClient("infisical", addr),
		addr:        addr,
		project:     strings.TrimSpace(s["project_id"]),
		environment: strings.TrimSpace(s["environment"]),
	}

	method, login := "", map[string]string{}
	switch id.Method {
	case AuthToken:
		method = "universal-auth"
		login["clientId"], login["clientSecret"] = strings.TrimSpace(id.Settings["client_id"]), id.Token
	case AuthOIDC:
		method = "oidc-auth"
		login["identityId"], login["jwt"] = strings.TrimSpace(id.Settings["identity_id"]), id.Token
	case AuthAmbient:
		method = "kubernetes-auth"
		jwt, err := serviceAccountToken()
		if err != nil {
			return nil, fmt.Errorf("infisical: %w", err)
		}
		login["identityId"], login["jwt"] = strings.TrimSpace(id.Settings["identity_id"]), jwt
	default:
		return nil, fmt.Errorf("infisical: unsupported auth method %q", id.Method)
	}
	if login["clientSecret"] == "" && login["jwt"] == "" {
		return nil, fmt.Errorf("infisical: no credential to present to %s", method)
	}
	if err := c.login(ctx, method, login); err != nil {
		return nil, err
	}
	return c, nil
}

type infisicalClient struct {
	http        *http.Client
	addr        *url.URL
	project     string
	environment string
	token       string
}

// do sends one request. elems are the path's segments after /api, each
// escaped here, so a secret's name cannot change which endpoint is called.
func (c *infisicalClient) do(ctx context.Context, method string, elems []string, query url.Values, body any) (int, []byte, error) {
	escaped := make([]string, len(elems))
	for i, e := range elems {
		escaped[i] = url.PathEscape(e)
	}
	u := *c.addr
	u.Path = c.addr.Path + "/api/" + strings.Join(elems, "/")
	u.RawPath = c.addr.EscapedPath() + "/api/" + strings.Join(escaped, "/")
	u.RawQuery = query.Encode()

	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return 0, nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// *url.Error repeats the method and URL this message already names.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return 0, nil, fmt.Errorf("infisical: %s %s: %w", method, u.Path, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	return resp.StatusCode, b, err
}

// infisicalReason is the server's own reason for a refusal. Infisical names
// ids, paths and secret names in it, and no values.
func infisicalReason(b []byte) string {
	var e struct {
		Message any `json:"message"` // text, or a list for a request it cannot validate
	}
	if json.Unmarshal(b, &e) != nil || e.Message == nil {
		return "no reason given"
	}
	if s, ok := e.Message.(string); ok {
		return s
	}
	list, _ := json.Marshal(e.Message)
	return string(list)
}

func (c *infisicalClient) login(ctx context.Context, method string, credential map[string]string) error {
	status, b, err := c.do(ctx, http.MethodPost, []string{"v1", "auth", method, "login"}, nil, credential)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		// 404 is an identity that does not exist, or that does not have
		// this auth method.
		return fmt.Errorf("infisical: %s login: %w (status %d: %s)", method, ErrPermission, status, infisicalReason(b))
	default:
		return fmt.Errorf("infisical: %s login failed with status %d: %s", method, status, infisicalReason(b))
	}
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.AccessToken == "" {
		return fmt.Errorf("infisical: %s login returned no access token", method)
	}
	c.token = out.AccessToken
	return nil
}

// Get reads the secret named by path's last segment, in the folder the rest
// of path names. Infisical expands ${...} references inside the value.
func (c *infisicalClient) Get(ctx context.Context, path, version string) (Secret, error) {
	path = strings.Trim(path, "/")
	if path == "" || strings.Contains(path, "..") {
		return Secret{}, fmt.Errorf("infisical: invalid secret path %q", path)
	}
	folder, name := "/", path
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		folder, name = "/"+path[:i], path[i+1:]
	}
	q := url.Values{"projectId": {c.project}, "environment": {c.environment}, "secretPath": {folder}}
	if version != "" {
		if n, err := strconv.Atoi(version); err != nil || n < 1 {
			return Secret{}, fmt.Errorf("infisical: version %q is not a positive whole number", version)
		}
		q.Set("version", version)
	}
	status, b, err := c.do(ctx, http.MethodGet, []string{"v4", "secrets", name}, q, nil)
	if err != nil {
		return Secret{}, err
	}
	where := fmt.Sprintf("%s in %s of environment %q", name, folder, c.environment)
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return Secret{}, fmt.Errorf("%w: %s (infisical: %s)", ErrNotFound, where, infisicalReason(b))
	case http.StatusUnauthorized, http.StatusForbidden:
		return Secret{}, fmt.Errorf("%w on %s (infisical: %s)", ErrPermission, where, infisicalReason(b))
	default:
		return Secret{}, fmt.Errorf("infisical: read %s: status %d: %s", where, status, infisicalReason(b))
	}
	var out struct {
		Secret *struct {
			Value   string `json:"secretValue"`
			Hidden  bool   `json:"secretValueHidden"`
			Version int    `json:"version"`
		} `json:"secret"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.Secret == nil {
		return Secret{}, fmt.Errorf("infisical: read %s: the response holds no secret", where)
	}
	if out.Secret.Hidden {
		// The value is then a placeholder, not an error status.
		return Secret{}, fmt.Errorf("%w on %s: the identity may see that the secret exists, but not read its value", ErrPermission, where)
	}
	return Secret{Value: []byte(out.Secret.Value), Version: strconv.Itoa(out.Secret.Version)}, nil
}

// Close revokes the access token, so it does not outlive the run that
// needed it. Best effort.
func (c *infisicalClient) Close() error {
	if c.token == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _ = c.do(ctx, http.MethodPost, []string{"v1", "auth", "token", "revoke"}, nil, map[string]string{"accessToken": c.token})
	c.token = ""
	return nil
}
