package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexTokenURL = "https://auth.openai.com/oauth/token"
	// forcedRefreshMinInterval bounds forced refreshes (see forceRefresh) to one
	// per account per window once the token endpoint has answered (new tokens or
	// a clear OAuth rejection), so an account whose fresh token is rejected too
	// does not rotate its refresh token on every request.
	forcedRefreshMinInterval = 5 * time.Minute
	// forcedRefreshRetryBackoff is the much shorter pause after a forced refresh
	// that failed without an OAuth verdict (transport error, timeout, 5xx). It
	// only stops requests queued behind the failed attempt from each repeating
	// it while holding the auth lock.
	forcedRefreshRetryBackoff = 15 * time.Second
)

// forcedRefreshThrottledError is returned by forceRefresh while the account is
// inside a refresh pause. firstInWindow is true for exactly one caller per
// pause, so callers can log the skip once rather than per request.
type forcedRefreshThrottledError struct {
	until         time.Time
	firstInWindow bool
}

func (e *forcedRefreshThrottledError) Error() string {
	return "forced token refresh skipped until " + e.until.UTC().Format(time.RFC3339)
}

// tokenRefreshHTTPError is a non-2xx answer from the OAuth token endpoint.
type tokenRefreshHTTPError struct {
	status int
	suffix string
}

func (e *tokenRefreshHTTPError) Error() string {
	return fmt.Sprintf("token refresh failed with HTTP %d%s", e.status, e.suffix)
}

// definitiveRefreshFailure reports whether the token endpoint itself refused the
// refresh (a 4xx such as invalid_grant or refresh_token_reused), as opposed to
// a failure that says nothing about the refresh token (transport, timeout, 5xx).
func definitiveRefreshFailure(err error) bool {
	httpErr, ok := errors.AsType[*tokenRefreshHTTPError](err)
	return ok && httpErr.status >= 400 && httpErr.status < 500 && httpErr.status != http.StatusRequestTimeout
}

type authManager struct {
	authFile    string
	refreshSkew time.Duration
	client      *http.Client
	mu          sync.Mutex
	// forcedPausedUntil blocks further forced refreshes until it passes, and
	// throttleNoted records that one caller was told about the current pause.
	// Both guarded by mu.
	forcedPausedUntil time.Time
	throttleNoted     bool
}

type accessMaterial struct {
	AccessToken string
	AccountID   string
	ExpiresAt   time.Time
	ExpiresIn   int64
	IssuedAt    time.Time
	Refreshed   bool
}

type authDocument struct {
	raw    map[string]any
	tokens tokenSet
}

type tokenSet struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

func (m *authManager) current(ctx context.Context) (accessMaterial, error) {
	return m.withLockedDocument(ctx, func(doc authDocument) (accessMaterial, error) {
		expiresAt, err := jwtExpiresAt(doc.tokens.AccessToken)
		if err != nil {
			return accessMaterial{}, err
		}
		if expiresAt.After(time.Now().Add(m.refreshSkew)) {
			return materialFromDocument(doc, expiresAt, false), nil
		}
		return m.refreshDocument(ctx, doc)
	})
}

// forceRefresh replaces an access token that upstream rejected with 401 although
// its JWT exp is still ahead (the session was invalidated server-side). Calls
// serialize on the mutex and the auth file lock, so concurrent requests holding
// the same rejected token share one refresh: the first one refreshes, the rest
// find a different token on disk and reuse it. After the token endpoint answers
// (success or an OAuth rejection) the account gets no further forced refresh
// for forcedRefreshMinInterval; after a failure without a verdict, only for
// forcedRefreshRetryBackoff. Calls inside a pause get forcedRefreshThrottledError.
func (m *authManager) forceRefresh(ctx context.Context, rejectedToken string) (accessMaterial, error) {
	return m.withLockedDocument(ctx, func(doc authDocument) (accessMaterial, error) {
		if doc.tokens.AccessToken != rejectedToken {
			expiresAt, err := jwtExpiresAt(doc.tokens.AccessToken)
			if err != nil {
				return accessMaterial{}, err
			}
			return materialFromDocument(doc, expiresAt, false), nil
		}
		now := time.Now()
		if now.Before(m.forcedPausedUntil) {
			first := !m.throttleNoted
			m.throttleNoted = true
			return accessMaterial{}, &forcedRefreshThrottledError{until: m.forcedPausedUntil, firstInWindow: first}
		}
		material, err := m.refreshDocument(ctx, doc)
		pause := forcedRefreshRetryBackoff
		if err == nil || definitiveRefreshFailure(err) {
			pause = forcedRefreshMinInterval
		}
		m.forcedPausedUntil = time.Now().Add(pause)
		m.throttleNoted = false
		return material, err
	})
}

// withLockedDocument runs fn on the current auth document while holding the
// in-process mutex and the cross-process file lock.
func (m *authManager) withLockedDocument(ctx context.Context, fn func(authDocument) (accessMaterial, error)) (accessMaterial, error) {
	if err := ctx.Err(); err != nil {
		return accessMaterial{}, err
	}
	// The file lock coordinates broker processes on platforms that support it.
	// The mutex also serializes refreshes inside this process on every platform.
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return accessMaterial{}, err
	}

	unlock, err := lockFile(m.authFile + ".lock")
	if err != nil {
		return accessMaterial{}, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return accessMaterial{}, err
	}

	doc, err := readAuthDocument(m.authFile)
	if err != nil {
		return accessMaterial{}, err
	}
	return fn(doc)
}

// refreshDocument exchanges doc's refresh token and persists the new tokens.
// The caller holds the locks taken by withLockedDocument. The exchange ignores
// cancellation of ctx (m.client carries its own timeout): once auth.openai.com
// rotates the refresh token, abandoning the response would lose the only copy
// of the new one, and the next refresh would fail as refresh_token_reused.
func (m *authManager) refreshDocument(ctx context.Context, doc authDocument) (accessMaterial, error) {
	if strings.TrimSpace(doc.tokens.RefreshToken) == "" {
		return accessMaterial{}, errors.New("Codex auth file is missing refresh_token")
	}
	refreshed, err := m.refresh(context.WithoutCancel(ctx), doc.tokens.RefreshToken)
	if err != nil {
		return accessMaterial{}, err
	}
	newAccessExpiresAt, err := jwtExpiresAt(refreshed.AccessToken)
	if err != nil {
		return accessMaterial{}, err
	}
	doc.tokens.AccessToken = refreshed.AccessToken
	if strings.TrimSpace(refreshed.RefreshToken) != "" {
		doc.tokens.RefreshToken = refreshed.RefreshToken
	}
	accountID, err := accountIDFromAccessToken(refreshed.AccessToken)
	if err != nil {
		return accessMaterial{}, err
	}
	doc.tokens.AccountID = accountID
	if err := writeAuthDocument(m.authFile, doc); err != nil {
		return accessMaterial{}, err
	}
	return materialFromDocument(doc, newAccessExpiresAt, true), nil
}

func (m *authManager) refresh(ctx context.Context, refreshToken string) (tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", codexClientID)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, codexTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.client.Do(req)
	if err != nil {
		return tokenResponse{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return tokenResponse{}, &tokenRefreshHTTPError{status: resp.StatusCode, suffix: oauthErrorSuffix(body)}
	}
	var parsed tokenResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return tokenResponse{}, err
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return tokenResponse{}, errors.New("token refresh response missing access_token")
	}
	return parsed, nil
}

func readAuthDocument(path string) (authDocument, error) {
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		return authDocument{}, err
	}
	var raw map[string]any
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return authDocument{}, err
	}
	tokensRaw, ok := raw["tokens"].(map[string]any)
	if !ok {
		return authDocument{}, errors.New("auth.json is missing tokens")
	}
	tokens := tokenSet{
		IDToken:      stringField(tokensRaw, "id_token"),
		AccessToken:  stringField(tokensRaw, "access_token"),
		RefreshToken: stringField(tokensRaw, "refresh_token"),
		AccountID:    stringField(tokensRaw, "account_id"),
	}
	if strings.TrimSpace(tokens.AccessToken) == "" {
		return authDocument{}, errors.New("auth.json is missing access_token")
	}
	if strings.TrimSpace(tokens.AccountID) == "" {
		accountID, err := accountIDFromAccessToken(tokens.AccessToken)
		if err != nil {
			return authDocument{}, err
		}
		tokens.AccountID = accountID
	}
	return authDocument{raw: raw, tokens: tokens}, nil
}

func writeAuthDocument(path string, doc authDocument) error {
	tokensRaw, ok := doc.raw["tokens"].(map[string]any)
	if !ok {
		tokensRaw = map[string]any{}
		doc.raw["tokens"] = tokensRaw
	}
	tokensRaw["id_token"] = doc.tokens.IDToken
	tokensRaw["access_token"] = doc.tokens.AccessToken
	tokensRaw["refresh_token"] = doc.tokens.RefreshToken
	tokensRaw["account_id"] = doc.tokens.AccountID
	doc.raw["last_refresh"] = time.Now().UTC().Format(time.RFC3339Nano)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc.raw); err != nil {
		return err
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".auth.json.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func materialFromDocument(doc authDocument, expiresAt time.Time, refreshed bool) accessMaterial {
	issuedAt, _ := jwtIssuedAt(doc.tokens.AccessToken)
	now := time.Now().UTC()
	return accessMaterial{
		AccessToken: doc.tokens.AccessToken,
		AccountID:   doc.tokens.AccountID,
		ExpiresAt:   expiresAt,
		ExpiresIn:   secondsUntil(expiresAt, now),
		IssuedAt:    issuedAt,
		Refreshed:   refreshed,
	}
}

func jwtExpiresAt(token string) (time.Time, error) {
	payload, err := jwtPayload(token)
	if err != nil {
		return time.Time{}, err
	}
	exp, ok := numericField(payload, "exp")
	if !ok {
		return time.Time{}, errors.New("JWT is missing exp")
	}
	return time.Unix(int64(exp), 0).UTC(), nil
}

func jwtIssuedAt(token string) (time.Time, error) {
	payload, err := jwtPayload(token)
	if err != nil {
		return time.Time{}, err
	}
	iat, ok := numericField(payload, "iat")
	if !ok {
		return time.Time{}, errors.New("JWT is missing iat")
	}
	return time.Unix(int64(iat), 0).UTC(), nil
}

func accountIDFromAccessToken(token string) (string, error) {
	payload, err := jwtPayload(token)
	if err != nil {
		return "", err
	}
	authRaw, ok := payload["https://api.openai.com/auth"].(map[string]any)
	if !ok {
		return "", errors.New("access token is missing ChatGPT auth claim")
	}
	accountID := stringField(authRaw, "chatgpt_account_id")
	if accountID == "" {
		return "", errors.New("access token is missing chatgpt_account_id")
	}
	return accountID, nil
}

func jwtPayload(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid JWT format")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

func oauthErrorSuffix(body []byte) string {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	code := stringField(parsed, "error")
	description := stringField(parsed, "error_description")
	switch {
	case code == "" && description == "":
		return ""
	case code == "":
		return ": " + redactTokenLikeText(description)
	case description == "":
		return ": " + redactTokenLikeText(code)
	default:
		return ": " + redactTokenLikeText(code) + ": " + redactTokenLikeText(description)
	}
}

func secretFingerprint(secret string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(secret)))
	return hex.EncodeToString(sum[:])[:12]
}

func numericField(m map[string]any, key string) (float64, bool) {
	switch value := m[key].(type) {
	case float64:
		return value, true
	case int64:
		return float64(value), true
	case json.Number:
		parsed, err := strconv.ParseFloat(string(value), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}
