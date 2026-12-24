// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// FeishuQRStart holds the device-registration QR session from Feishu / Lark.
type FeishuQRStart struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code,omitempty"`
	VerifyURL  string `json:"qr_url"`
	QRSVG      string `json:"qr_svg"`
	Domain     string `json:"domain"`
	Interval   int    `json:"interval"`
	ExpiresIn  int    `json:"expires_in"`
}

// FeishuQRStatus holds the polled result of one-click Feishu bot creation.
type FeishuQRStatus struct {
	Status    string `json:"status"` // wait | confirmed | expired | error
	AppID     string `json:"app_id,omitempty"`
	AppSecret string `json:"app_secret,omitempty"`
	OpenID    string `json:"open_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

func feishuAccountsURL(domain string) string {
	switch strings.ToLower(strings.TrimSpace(domain)) {
	case "", "feishu":
		return "https://accounts.feishu.cn/oauth/v1/app/registration"
	case "lark":
		return "https://accounts.larksuite.com/oauth/v1/app/registration"
	default:
		return strings.TrimRight(domain, "/") + "/oauth/v1/app/registration"
	}
}

// StartFeishuQR initiates Feishu's official one-click QR bot registration so
// the user can scan with mobile Feishu without visiting the Developer Console.
func StartFeishuQR(ctx context.Context, domain string) (FeishuQRStart, error) {
	if strings.TrimSpace(domain) == "" {
		domain = "feishu"
	}
	client := newHTTPClient(15 * time.Second)
	form := url.Values{
		"action":            {"begin"},
		"archetype":         {"PersonalAgent"},
		"auth_method":       {"client_secret"},
		"request_user_info": {"open_id"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, feishuAccountsURL(domain), strings.NewReader(form.Encode()))
	if err != nil {
		return FeishuQRStart{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return FeishuQRStart{}, fmt.Errorf("feishu qr begin: %w", err)
	}
	defer resp.Body.Close()

	var raw struct {
		Code                    int    `json:"code"`
		Error                   string `json:"error"`
		ErrorDescription        string `json:"error_description"`
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		VerificationURI         string `json:"verification_uri"`
		Interval                int    `json:"interval"`
		ExpiresIn               int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&raw); err != nil {
		return FeishuQRStart{}, fmt.Errorf("feishu qr begin decode: %w", err)
	}
	verifyURL := raw.VerificationURIComplete
	if verifyURL == "" {
		verifyURL = raw.VerificationURI
	}
	if raw.DeviceCode == "" || verifyURL == "" {
		msg := raw.ErrorDescription
		if msg == "" {
			msg = raw.Error
		}
		return FeishuQRStart{}, fmt.Errorf("feishu qr begin failed (HTTP %d, code %d): %s", resp.StatusCode, raw.Code, msg)
	}
	svg := ""
	if m, err := EncodeQR(verifyURL); err == nil {
		svg = m.SVG()
	}
	if raw.Interval <= 0 {
		raw.Interval = 5
	}
	if raw.ExpiresIn <= 0 {
		raw.ExpiresIn = 300
	}
	return FeishuQRStart{
		DeviceCode: raw.DeviceCode,
		UserCode:   raw.UserCode,
		VerifyURL:  verifyURL,
		QRSVG:      svg,
		Domain:     domain,
		Interval:   raw.Interval,
		ExpiresIn:  raw.ExpiresIn,
	}, nil
}

// PollFeishuQR polls Feishu's registration endpoint until the user confirms on
// mobile Feishu and returns the newly provisioned client_id & client_secret.
func PollFeishuQR(ctx context.Context, domain, deviceCode string) (FeishuQRStatus, error) {
	client := newHTTPClient(15 * time.Second)
	form := url.Values{
		"action":      {"poll"},
		"device_code": {deviceCode},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, feishuAccountsURL(domain), strings.NewReader(form.Encode()))
	if err != nil {
		return FeishuQRStatus{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return FeishuQRStatus{}, fmt.Errorf("feishu qr poll: %w", err)
	}
	defer resp.Body.Close()

	var raw struct {
		Code             int    `json:"code"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
		ClientID         string `json:"client_id"`
		ClientSecret     string `json:"client_secret"`
		UserInfo         struct {
			OpenID string `json:"open_id"`
		} `json:"user_info"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&raw); err != nil {
		return FeishuQRStatus{}, err
	}
	if raw.ClientID != "" && raw.ClientSecret != "" {
		return FeishuQRStatus{
			Status:    "confirmed",
			AppID:     raw.ClientID,
			AppSecret: raw.ClientSecret,
			OpenID:    raw.UserInfo.OpenID,
		}, nil
	}
	errCode := strings.ToLower(raw.Error)
	if errCode == "authorization_pending" || errCode == "slow_down" || raw.Code == 20094 {
		return FeishuQRStatus{Status: "wait"}, nil
	}
	if errCode == "expired_token" || errCode == "access_denied" {
		return FeishuQRStatus{Status: "expired", Error: raw.ErrorDescription}, nil
	}
	return FeishuQRStatus{Status: "wait"}, nil
}
