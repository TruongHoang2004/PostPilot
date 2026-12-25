package youtube

import (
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

const consentPage = "https://accounts.google.com/o/oauth2/v2/auth"

// scopes: upload publishes, readonly names the channel and tells what became of a video.
var scopes = []string{"https://www.googleapis.com/auth/youtube.upload", "https://www.googleapis.com/auth/youtube.readonly"}

const replyLimit = 20 * time.Second

// What people read when a channel could not be connected.
const (
	connectDenied     = "Bạn chưa cấp quyền cho PostPilot."
	connectIncomplete = "Google chưa cấp đủ quyền YouTube. Kết nối lại và chọn mọi quyền."
	connectNotLasting = "Google chưa cấp quyền lâu dài. Kết nối lại."
	connectNoChannel  = "Tài khoản Google này chưa có kênh YouTube."
	connectNotEnabled = "Ứng dụng Google của PostPilot chưa bật YouTube Data API."
	connectUnread     = "Chưa đọc được kênh YouTube. Thử lại."
	connectRefused    = "YouTube chưa chấp nhận kết nối. Thử lại."
)

// ExplainRefusal implements domain.RefusalExplainer.
func (a *Adapter) ExplainRefusal(code string) string {
	if code == "access_denied" {
		return connectDenied
	}
	return connectRefused
}

// AuthURL returns Google's consent page. Only with prompt=consent does Google give a refresh token every time.
func (a *Adapter) AuthURL(app domain.OAuthApp, req domain.AuthRequest) string {
	return consentPage + "?" + url.Values{
		"client_id": {app.ClientID}, "redirect_uri": {app.RedirectURI}, "response_type": {"code"}, "scope": {strings.Join(scopes, " ")},
		"access_type": {"offline"}, "prompt": {"consent"}, "state": {req.State},
		"code_challenge": {req.CodeChallenge}, "code_challenge_method": {"S256"},
	}.Encode()
}

// tokenAnswer is what Google's token address answers, in both cases.
type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`

	RefreshExpiresIn int64 `json:"refresh_token_expires_in"` // only of applications whose access is limited in time
}

func (t tokenAnswer) expiry(now time.Time, seconds int64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return now.Add(time.Duration(min(seconds, 10*365*24*60*60)) * time.Second).UTC()
}

// token asks for a token. ok is false when Google gave none.
func (a *Adapter) token(ctx context.Context, form url.Values) (answer tokenAnswer, ok bool) {
	got, err := a.oauth(ctx, "/token", form)
	if err != nil || json.Unmarshal(got.Body, &answer) != nil {
		return tokenAnswer{}, false
	}
	return answer, got.Status == http.StatusOK && answer.AccessToken != ""
}

func (a *Adapter) oauth(ctx context.Context, path string, form url.Values) (rest.Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, a.reply)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.OAuthBaseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return rest.Answer{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return rest.Do(a.http, req)
}

// Revoke implements domain.AccessRevoker. The refresh token takes its access tokens along.
func (a *Adapter) Revoke(ctx context.Context, _ domain.OAuthApp, held domain.TokenGrant) error {
	answer, err := a.oauth(ctx, "/revoke", url.Values{"token": {held.RefreshToken}})
	if err != nil {
		return silence("revoke the access", err)
	}
	var refused tokenAnswer
	if answer.Status == http.StatusOK || json.Unmarshal(answer.Body, &refused) == nil && refused.Error == "invalid_token" { // gone already
		return nil
	}
	return fmt.Errorf("youtube: revoke the access: HTTP %d", answer.Status)
}

// Exchange trades the code for tokens. People can take single permissions out on Google's page.
func (a *Adapter) Exchange(ctx context.Context, app domain.OAuthApp, code, codeVerifier string) (*domain.ConnectGrant, error) {
	now := a.now()
	answer, ok := a.token(ctx, url.Values{"grant_type": {"authorization_code"}, "client_id": {app.ClientID}, "client_secret": {app.ClientSecret},
		"redirect_uri": {app.RedirectURI}, "code": {code}, "code_verifier": {codeVerifier}})
	if !ok {
		return nil, &domain.ConnectError{Message: connectRefused}
	}
	if answer.RefreshToken == "" {
		return nil, &domain.ConnectError{Message: connectNotLasting}
	}
	granted := strings.Fields(answer.Scope)
	for _, scope := range scopes {
		if !slices.Contains(granted, scope) {
			return nil, &domain.ConnectError{Message: connectIncomplete}
		}
	}
	return &domain.ConnectGrant{AccessToken: answer.AccessToken, RefreshToken: answer.RefreshToken,
		ExpiresAt: answer.expiry(now, answer.ExpiresIn), RefreshExpiresAt: answer.expiry(now, answer.RefreshExpiresIn)}, nil
}

// ListAccounts returns the one channel the person has chosen on Google's page.
func (a *Adapter) ListAccounts(ctx context.Context, _ domain.OAuthApp, grant domain.ConnectGrant) (*domain.ConnectListing, error) {
	id, name, err := a.channel(ctx, grant.AccessToken)
	if err != nil {
		text := connectUnread
		if refused, ok := asAPIError(err); ok && refused.reason == "youtubeSignupRequired" {
			text = connectNoChannel
		} else if ok && refused.reason == "accessNotConfigured" {
			text = connectNotEnabled
		}
		return nil, &domain.ConnectError{Message: text}
	}
	if id == "" {
		return nil, &domain.ConnectError{Message: connectNoChannel}
	}
	return &domain.ConnectListing{AccountID: id, AccountName: name, Accounts: []domain.ConnectableAccount{{
		ExternalID: id, Name: name, AccessToken: grant.AccessToken, RefreshToken: grant.RefreshToken,
		ExpiresAt: grant.ExpiresAt, RefreshExpiresAt: grant.RefreshExpiresAt,
	}}}, nil
}

// channel returns the channel a token belongs to; no id: there is none.
func (a *Adapter) channel(ctx context.Context, token string) (id, name string, err error) {
	const call = "read the channel"
	ctx, cancel := context.WithTimeout(ctx, a.reply)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.APIBaseURL+"/youtube/v3/channels?part=snippet&mine=true", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	answer, err := rest.Do(a.http, req)
	if err != nil {
		return "", "", silence(call, err)
	}
	if answer.Status != http.StatusOK {
		return "", "", a.refusal(call, answer)
	}
	var channels struct {
		Items []struct {
			ID      string `json:"id"`
			Snippet struct {
				Title string `json:"title"`
			} `json:"snippet"`
		} `json:"items"`
	}
	if json.Unmarshal(answer.Body, &channels) != nil {
		return "", "", unclear(call, answer.Status, "the answer is not readable")
	}
	if len(channels.Items) == 0 {
		return "", "", nil
	}
	return channels.Items[0].ID, domain.CleanLine(channels.Items[0].Snippet.Title), nil
}

// Refresh implements domain.TokenRefresher. Google keeps the refresh token as it is.
func (a *Adapter) Refresh(ctx context.Context, app domain.OAuthApp, refreshToken string) (*domain.TokenGrant, error) {
	now := a.now()
	answer, ok := a.token(ctx, url.Values{"grant_type": {"refresh_token"}, "client_id": {app.ClientID}, "client_secret": {app.ClientSecret}, "refresh_token": {refreshToken}})
	switch {
	case ok:
		return &domain.TokenGrant{AccessToken: answer.AccessToken, ExpiresAt: answer.expiry(now, answer.ExpiresIn),
			RefreshToken: answer.RefreshToken, RefreshExpiresAt: answer.expiry(now, answer.RefreshExpiresIn)}, nil
	case answer.Error == "invalid_grant": // revoked, expired, or unused for six months
		return nil, domain.ErrRefreshRejected
	}
	return nil, errors.New("youtube: no new access token")
}

// VerifyToken asks for the channel of the token.
func (a *Adapter) VerifyToken(ctx context.Context, token string) (*domain.TokenHealthResult, error) {
	id, name, err := a.channel(ctx, token)
	if refused, ok := asAPIError(err); ok && refused.token {
		return &domain.TokenHealthResult{}, nil
	}
	if err == nil && id == "" { // it is gone, or moved; one such answer does not disconnect the channel
		err = &apiError{call: "read the channel", detail: "the account has none", text: refusalTexts["youtubeSignupRequired"]}
	}
	if err != nil {
		return nil, err
	}
	return &domain.TokenHealthResult{IsValid: true, AccountID: id, AccountName: name, Scopes: scopes, Info: domain.TokenInfo{IsValid: true, Type: "USER", Scopes: scopes}}, nil
}
