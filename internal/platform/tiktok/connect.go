package tiktok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/rest"
)

const consentPage = "https://www.tiktok.com/v2/auth/authorize/"

// scopes: the first one names the account, the second one sends videos into its inbox.
var scopes = []string{"user.info.basic", "video.upload"}

const callTimeout = 20 * time.Second

// What people read when an account could not be connected.
const (
	connectDenied     = "Bạn chưa cấp quyền cho PostPilot."
	connectIncomplete = "Bạn chưa cấp đủ quyền TikTok. Kết nối lại và chọn mọi quyền."
	connectNotLasting = "TikTok chưa cấp quyền lâu dài. Kết nối lại."
	connectUnread     = "Chưa đọc được tài khoản TikTok. Thử lại."
	connectRefused    = "TikTok chưa chấp nhận kết nối. Thử lại."
)

// ExplainRefusal implements domain.RefusalExplainer.
func (a *Adapter) ExplainRefusal(code string) string {
	if code == "access_denied" {
		return connectDenied
	}
	return connectRefused
}

// AuthURL returns TikTok's consent page. It has no PKCE for web pages: the signed state protects the way back. Without
// disable_auto_auth, someone who is signed in would be sent back at once, without seeing which account it is.
func (a *Adapter) AuthURL(app domain.OAuthApp, req domain.AuthRequest) string {
	return consentPage + "?" + url.Values{
		"client_key": {app.ClientID}, "redirect_uri": {app.RedirectURI}, "response_type": {"code"}, "scope": {strings.Join(scopes, ",")},
		"state": {req.State}, "disable_auto_auth": {"1"},
	}.Encode()
}

// tokenAnswer is what TikTok's token addresses answer. A refusal can come with HTTP 200.
type tokenAnswer struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	RefreshExpiresIn int64  `json:"refresh_expires_in"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
}

func (t tokenAnswer) expiry(now time.Time, seconds int64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return now.Add(time.Duration(min(seconds, 10*365*24*60*60)) * time.Second).UTC()
}

// token asks for tokens. ok is false when TikTok gave none.
func (a *Adapter) token(ctx context.Context, app domain.OAuthApp, form url.Values) (answer tokenAnswer, ok bool) {
	got, err := a.oauth(ctx, app, "/v2/oauth/token/", form)
	if err != nil || json.Unmarshal(got.Body, &answer) != nil {
		return tokenAnswer{}, false
	}
	return answer, got.Status == http.StatusOK && answer.Error == "" && answer.AccessToken != ""
}

func (a *Adapter) oauth(ctx context.Context, app domain.OAuthApp, path string, form url.Values) (rest.Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	form.Set("client_key", app.ClientID)
	form.Set("client_secret", app.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return rest.Answer{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return rest.Do(a.http, req)
}

// Exchange trades the code for tokens. People can switch single permissions off on TikTok's page.
func (a *Adapter) Exchange(ctx context.Context, app domain.OAuthApp, code, _ string) (*domain.ConnectGrant, error) {
	now := a.now()
	answer, ok := a.token(ctx, app, url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {app.RedirectURI}, "code": {code}})
	if !ok {
		return nil, &domain.ConnectError{Message: connectRefused}
	}
	if answer.RefreshToken == "" {
		return nil, &domain.ConnectError{Message: connectNotLasting}
	}
	granted := strings.FieldsFunc(answer.Scope, func(r rune) bool { return r == ',' || r == ' ' })
	for _, scope := range scopes {
		if !slices.Contains(granted, scope) {
			return nil, &domain.ConnectError{Message: connectIncomplete}
		}
	}
	return &domain.ConnectGrant{AccessToken: answer.AccessToken, RefreshToken: answer.RefreshToken,
		ExpiresAt: answer.expiry(now, answer.ExpiresIn), RefreshExpiresAt: answer.expiry(now, answer.RefreshExpiresIn)}, nil
}

// ListAccounts returns the one account the grant belongs to.
func (a *Adapter) ListAccounts(ctx context.Context, _ domain.OAuthApp, grant domain.ConnectGrant) (*domain.ConnectListing, error) {
	id, name, err := a.account(ctx, grant.AccessToken)
	if err != nil {
		return nil, &domain.ConnectError{Message: connectUnread}
	}
	return &domain.ConnectListing{AccountID: id, AccountName: name, Accounts: []domain.ConnectableAccount{{
		ExternalID: id, Name: name, AccessToken: grant.AccessToken, RefreshToken: grant.RefreshToken,
		ExpiresAt: grant.ExpiresAt, RefreshExpiresAt: grant.RefreshExpiresAt,
	}}}, nil
}

// account returns the account a token belongs to.
func (a *Adapter) account(ctx context.Context, token string) (id, name string, err error) {
	const call = "read the account"
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	got, err := a.ask(ctx, token, http.MethodGet, "/v2/user/info/?fields=open_id,display_name", nil)
	if err != nil {
		return "", "", asking(silence(call, err), "")
	}
	if !got.ok() {
		return "", "", asking(refused(call, got), got.word)
	}
	var data struct {
		User struct {
			OpenID      string `json:"open_id"`
			DisplayName string `json:"display_name"`
		} `json:"user"`
	}
	if json.Unmarshal(got.data, &data) != nil || data.User.OpenID == "" {
		return "", "", asking(unreadable(call, got), "")
	}
	return data.User.OpenID, domain.CleanLine(data.User.DisplayName), nil
}

// Refresh implements domain.TokenRefresher. TikTok replaces the refresh token every time.
func (a *Adapter) Refresh(ctx context.Context, app domain.OAuthApp, refreshToken string) (*domain.TokenGrant, error) {
	now := a.now()
	answer, ok := a.token(ctx, app, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}})
	switch {
	case ok:
		return &domain.TokenGrant{AccessToken: answer.AccessToken, ExpiresAt: answer.expiry(now, answer.ExpiresIn),
			RefreshToken: answer.RefreshToken, RefreshExpiresAt: answer.expiry(now, answer.RefreshExpiresIn)}, nil
	case answer.Error == "invalid_grant": // expired, revoked, or replaced long ago
		return nil, domain.ErrRefreshRejected
	}
	return nil, errors.New("tiktok: no new access token")
}

// Revoke implements domain.AccessRevoker. TikTok wants an access token that works, and those live for hours only.
func (a *Adapter) Revoke(ctx context.Context, app domain.OAuthApp, held domain.TokenGrant) error {
	if held.AccessToken != "" && held.ExpiresAt.After(a.now()) {
		answered, err := a.revoke(ctx, app, held.AccessToken)
		if err == nil || !answered {
			return err
		}
	}
	grant, err := a.Refresh(ctx, app, held.RefreshToken)
	if errors.Is(err, domain.ErrRefreshRejected) {
		return nil // there is no access left
	}
	if err != nil {
		return err
	}
	_, err = a.revoke(ctx, app, grant.AccessToken)
	return err
}

func (a *Adapter) revoke(ctx context.Context, app domain.OAuthApp, token string) (answered bool, err error) {
	const call = "revoke the access"
	got, err := a.oauth(ctx, app, "/v2/oauth/revoke/", url.Values{"token": {token}})
	if err != nil {
		return false, silence(call, err)
	}
	var answer tokenAnswer
	_ = json.Unmarshal(got.Body, &answer) // after a success there may be nothing to read
	if got.Status != http.StatusOK || answer.Error != "" {
		return true, fmt.Errorf("tiktok: %s: HTTP %d", call, got.Status)
	}
	return true, nil
}

// VerifyToken asks for the account of the token.
func (a *Adapter) VerifyToken(ctx context.Context, token string) (*domain.TokenHealthResult, error) {
	id, name, err := a.account(ctx, token)
	if e, ok := asAPIError(err); ok && e.token {
		return &domain.TokenHealthResult{}, nil
	}
	if err != nil {
		return nil, err
	}
	return &domain.TokenHealthResult{IsValid: true, AccountID: id, AccountName: name, Scopes: scopes, Info: domain.TokenInfo{IsValid: true, Type: "USER", Scopes: scopes}}, nil
}

// reply is an answer of TikTok outside the token addresses. All of them have the same form.
type reply struct {
	rest.Answer
	word  string // TikTok's word for what happened: "ok", or what went wrong; "": it said nothing that can be read
	logID string // with it TikTok's support finds the call
	data  json.RawMessage
}

func (r reply) ok() bool { return r.Status == http.StatusOK && r.word == "ok" }

func (a *Adapter) ask(ctx context.Context, token, method, path string, body []byte) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	answer, err := rest.Do(a.http, req)
	got := reply{Answer: answer}
	var envelope struct {
		Data  json.RawMessage `json:"data"`
		Error struct {
			Code  string `json:"code"`
			LogID string `json:"log_id"`
		} `json:"error"`
	}
	if err == nil && json.Unmarshal(answer.Body, &envelope) == nil {
		got.word, got.data = wordOf(envelope.Error.Code), envelope.Data
		if logForm.MatchString(envelope.Error.LogID) {
			got.logID = envelope.Error.LogID
		}
	}
	return got, err
}
