package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultResetCreditsURL = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	resetUsageMaxAge       = 8 * time.Second
)

type resetAccess struct {
	acct   *account
	access accessMaterial
}

type resetUpstream struct {
	proxy      *responsesProxy
	client     *http.Client
	creditsURL string
	usageCache sync.Map // account ID -> *resetCachedUsage
}

type resetAccountContextKey struct{}

type resetAccountTransport struct {
	http.RoundTripper
}

func (t resetAccountTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// The shared 401 recovery can update the account header. A schedule may
	// only use the original account, even if its auth file has been replaced.
	if r.Context().Value(resetAccountContextKey{}) != r.Header.Get("ChatGPT-Account-Id") {
		return nil, errors.New("account changed during reset request")
	}
	return t.RoundTripper.RoundTrip(r)
}

func newResetUpstream(proxy *responsesProxy, creditsURL string) *resetUpstream {
	return &resetUpstream{
		proxy:      proxy,
		creditsURL: creditsURL,
		client: &http.Client{
			Transport: resetAccountTransport{http.DefaultTransport},
			Timeout:   30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func resetAccountHint(id string) string {
	return id[max(0, len(id)-6):]
}

func resetAccountHandle(id string) string {
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:16])
}

func loadResetAccess(ctx context.Context, acct *account) (resetAccess, error) {
	access, err := acct.mgr.current(ctx)
	if err != nil {
		return resetAccess{}, resetTransient("Codex account authentication is unavailable")
	}
	if access.AccountID == "" {
		return resetAccess{}, errors.New("Codex authentication has no account ID")
	}
	return resetAccess{acct, access}, nil
}

func (u *resetUpstream) findAccount(ctx context.Context, id string) (resetAccess, error) {
	var accessErr error
	for _, acct := range u.proxy.pool.accounts {
		a, err := loadResetAccess(ctx, acct)
		if err != nil {
			accessErr = err
		} else if a.access.AccountID == id {
			return a, nil
		}
	}
	if accessErr != nil {
		return resetAccess{}, accessErr
	}
	return resetAccess{}, errors.New("the scheduled Codex account is not configured")
}

type resetTransient string

func (e resetTransient) Error() string { return string(e) }

type resetConsumeRejection struct {
	status  int
	message string
}

func (e resetConsumeRejection) Error() string { return e.message }

type resetConsumeOutcome bool

const (
	resetAmbiguous resetConsumeOutcome = false
	resetRejected  resetConsumeOutcome = true
)

func resetRetryable(err error) bool {
	_, ok := errors.AsType[resetTransient](err)
	if ok {
		return true
	}
	rejection, ok := errors.AsType[resetConsumeRejection](err)
	return ok && rejection.status == http.StatusTooManyRequests
}

func (u *resetUpstream) request(ctx context.Context, a resetAccess, method, endpoint string, body []byte, out any) error {
	ctx = context.WithValue(ctx, resetAccountContextKey{}, a.access.AccountID)
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid reset upstream endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+a.access.AccessToken)
	req.Header.Set("ChatGPT-Account-Id", a.access.AccountID)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OpenAI-Beta", "codex-1")
	req.Header.Set("Originator", "Codex Desktop")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	var canReplay func([]byte) bool
	if method == http.MethodPost {
		canReplay = isResetErrorBody
	}
	resp, _, err := u.proxy.doWithAuthRecoveryIf(u.client, a.acct, a.access, req, canReplay)
	if err != nil {
		return resetTransient("reset upstream request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := fmt.Sprintf("reset upstream returned HTTP %d", resp.StatusCode)
		var rejected bool
		if method == http.MethodPost {
			data, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024+1))
			rejected = err == nil && resp.StatusCode >= 400 && resp.StatusCode < 500 && isResetErrorBody(data)
			if detail := resetConsumeError(data, resp.Header.Get("Content-Type"), a.access); detail != "" {
				message = detail
			}
		}
		if rejected {
			return resetConsumeRejection{resp.StatusCode, message}
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return resetTransient(message)
		}
		return errors.New(message)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32*1024))
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024+1))
	if err != nil || len(data) > 256*1024 || json.Unmarshal(data, out) != nil {
		return resetTransient("reset upstream returned unreadable JSON")
	}
	return nil
}

func isResetErrorBody(body []byte) bool {
	if len(body) > 16*1024 {
		return false
	}
	var parsed map[string]any
	if json.Unmarshal(body, &parsed) != nil {
		return false
	}
	for _, key := range []string{"error", "detail"} {
		switch field := parsed[key].(type) {
		case string:
			if field != "" {
				return true
			}
		case map[string]any:
			if len(field) != 0 {
				return true
			}
		}
	}
	return false
}

func resetConsumeError(body []byte, contentType string, access accessMaterial) string {
	if len(body) > 16*1024 {
		return ""
	}
	var parsed map[string]any
	var message string
	if json.Unmarshal(body, &parsed) == nil {
		for _, key := range []string{"message", "detail", "error"} {
			if text, ok := parsed[key].(string); ok && text != "" {
				message = text
				break
			}
			if fields, ok := parsed[key].(map[string]any); ok {
				if text, ok := fields["message"].(string); ok && text != "" {
					message = text
					break
				}
			}
		}
	} else if strings.HasPrefix(contentType, "text/plain") {
		message = string(body)
	}
	for _, secret := range []string{access.AccessToken, access.AccountID} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	return redactTokenLikeText(message)
}

type resetCredit struct {
	ID                string     `json:"id"`
	Status            string     `json:"status"`
	ExpiresAt         time.Time  `json:"expires_at"`
	Title             string     `json:"title,omitempty"`
	IsSupportedByPlan *bool      `json:"is_supported_by_plan,omitempty"`
	RedeemStartedAt   *time.Time `json:"-"`
	RedeemedAt        *time.Time `json:"-"`
}

func (c *resetCredit) UnmarshalJSON(data []byte) error {
	type plain resetCredit
	wire := struct {
		*plain
		CreditID        string     `json:"credit_id"`
		RedeemStartedAt *time.Time `json:"redeem_started_at"`
		RedeemedAt      *time.Time `json:"redeemed_at"`
	}{plain: (*plain)(c)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if c.ID == "" {
		c.ID = wire.CreditID
	}
	c.RedeemStartedAt, c.RedeemedAt = wire.RedeemStartedAt, wire.RedeemedAt
	return nil
}

type resetInventory struct {
	Credits        []resetCredit `json:"credits"`
	AvailableCount *int          `json:"available_count"`
}

func (inv resetInventory) find(id string) (resetCredit, int) {
	var target resetCredit
	var matches int
	for _, credit := range inv.Credits {
		if credit.ID == id {
			target = credit
			matches++
		}
	}
	return target, matches
}

func (inv resetInventory) rejectReason(id string, expiry time.Time) string {
	credit, matches := inv.find(id)
	switch {
	case matches != 1:
		return fmt.Sprintf("exact target is not available; found %d matches", matches)
	case credit.RedeemStartedAt != nil || credit.RedeemedAt != nil:
		return "target credit already started redeeming elsewhere or was already redeemed"
	case credit.Status != "available":
		return "exact target is not available"
	case credit.IsSupportedByPlan != nil && !*credit.IsSupportedByPlan:
		return "target credit is not supported by this plan"
	case !credit.ExpiresAt.Equal(expiry):
		return "target expiry changed"
	}
	return ""
}

func (u *resetUpstream) inventory(ctx context.Context, a resetAccess) (resetInventory, error) {
	wire := struct {
		resetInventory
		LegacyCredits []resetCredit `json:"rate_limit_reset_credits"`
		Summary       struct {
			AvailableCount *int `json:"available_count"`
		} `json:"summary"`
	}{}
	if err := u.request(ctx, a, http.MethodGet, u.creditsURL, nil, &wire); err != nil {
		return resetInventory{}, err
	}
	if wire.Credits == nil {
		wire.Credits = wire.LegacyCredits
	}
	if wire.AvailableCount == nil {
		wire.AvailableCount = wire.Summary.AvailableCount
	}
	if wire.Credits == nil || (wire.AvailableCount != nil && *wire.AvailableCount < 0) {
		return resetInventory{}, resetTransient("reset upstream returned invalid inventory")
	}
	return wire.resetInventory, nil
}

func (u *resetUpstream) consume(ctx context.Context, a resetAccess, job resetJob) (resetConsumeOutcome, error) {
	body, err := json.Marshal(struct {
		CreditID        string `json:"credit_id"`
		RedeemRequestID string `json:"redeem_request_id"`
	}{job.CreditID, job.RedeemRequestID})
	if err != nil {
		return resetAmbiguous, err
	}
	if err := u.request(ctx, a, http.MethodPost, u.creditsURL+"/consume", body, nil); err != nil {
		if _, rejected := errors.AsType[resetConsumeRejection](err); rejected {
			return resetRejected, err
		}
		return resetAmbiguous, err
	}
	u.usageCache.Delete(job.AccountID)
	return resetAmbiguous, nil
}

type resetUsageWindow struct {
	UsedPercent        *float64 `json:"used_percent,omitempty"`
	LimitWindowSeconds *int64   `json:"limit_window_seconds,omitempty"`
	ResetAfterSeconds  *int64   `json:"reset_after_seconds,omitempty"`
	ResetAt            *int64   `json:"reset_at,omitempty"`
}

type resetUsageRateLimit struct {
	Allowed         *bool             `json:"allowed,omitempty"`
	LimitReached    *bool             `json:"limit_reached,omitempty"`
	PrimaryWindow   *resetUsageWindow `json:"primary_window"`
	SecondaryWindow *resetUsageWindow `json:"secondary_window"`
}

type resetUsage struct {
	PlanType              string                   `json:"plan_type"`
	RateLimit             *resetUsageRateLimit     `json:"rate_limit"`
	Credits               *resetUsageCredits       `json:"credits,omitempty"`
	RateLimitResetCredits *resetUsageCreditSummary `json:"rate_limit_reset_credits,omitempty"`
}

type resetUsageCreditSummary struct {
	AvailableCount           *int `json:"available_count,omitempty"`
	ApplicableAvailableCount *int `json:"applicable_available_count,omitempty"`
}

type resetUsageCredits struct {
	HasCredits          *bool    `json:"has_credits,omitempty"`
	Unlimited           *bool    `json:"unlimited,omitempty"`
	OverageLimitReached *bool    `json:"overage_limit_reached,omitempty"`
	Balance             *float64 `json:"balance,omitempty"`
	ApproxLocalMessages []int64  `json:"approx_local_messages,omitempty"`
	ApproxCloudMessages []int64  `json:"approx_cloud_messages,omitempty"`
}

func (c *resetUsageCredits) UnmarshalJSON(data []byte) error {
	type plain resetUsageCredits
	wire := struct {
		*plain
		Balance json.RawMessage `json:"balance"`
	}{plain: (*plain)(c)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	var value string
	if json.Unmarshal(wire.Balance, &value) != nil {
		value = string(wire.Balance)
	}
	if balance, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && !math.IsNaN(balance) && !math.IsInf(balance, 0) {
		c.Balance = &balance
	}
	return nil
}

type resetCachedUsage struct {
	mu        sync.Mutex
	fetchedAt time.Time
	usage     resetUsage
}

func (u *resetUpstream) usage(ctx context.Context, a resetAccess) (resetUsage, error) {
	value, ok := u.usageCache.Load(a.access.AccountID)
	if !ok {
		value, _ = u.usageCache.LoadOrStore(a.access.AccountID, &resetCachedUsage{})
	}
	entry := value.(*resetCachedUsage)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if time.Since(entry.fetchedAt) < resetUsageMaxAge {
		return entry.usage, nil
	}
	var usage resetUsage
	if err := u.request(ctx, a, http.MethodGet, u.proxy.cfg.usageURL, nil, &usage); err != nil {
		return resetUsage{}, err
	}
	entry.fetchedAt = time.Now()
	entry.usage = usage
	return usage, nil
}
