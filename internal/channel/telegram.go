// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
)

const (
	telegramMaxCallbackDataBytes = 64
	telegramInitialBackoff       = time.Second
	telegramMaxBackoff           = 30 * time.Second
)

// TelegramDriver connects to the Telegram Bot API via getUpdates long-polling
// (zero public IP required) and renders InlineKeyboard approval buttons.
type TelegramDriver struct {
	cfg    config.TelegramConfig
	client *http.Client
}

// NewTelegramDriver creates a Telegram long-polling driver.
func NewTelegramDriver(cfg config.TelegramConfig) *TelegramDriver {
	return &TelegramDriver{
		cfg:    cfg,
		client: newHTTPClient(45 * time.Second),
	}
}

func (d *TelegramDriver) Name() string { return PlatformTelegram }

// TelegramBotInfo holds basic bot identity from Telegram's getMe API.
type TelegramBotInfo struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

// GetMe verifies the bot token and returns the bot's username for building
// one-scan deep-link QR codes (https://t.me/<username>?start=pair_<code>).
func (d *TelegramDriver) GetMe(ctx context.Context) (TelegramBotInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.apiURL("getMe"), nil)
	if err != nil {
		return TelegramBotInfo{}, d.sanitizeErr("telegram getMe", err)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return TelegramBotInfo{}, d.sanitizeErr("telegram getMe", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return TelegramBotInfo{}, fmt.Errorf("telegram getMe HTTP %d", resp.StatusCode)
	}
	var res struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      TelegramBotInfo `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return TelegramBotInfo{}, d.sanitizeErr("telegram getMe decode", err)
	}
	if !res.OK || res.Result.Username == "" {
		return TelegramBotInfo{}, fmt.Errorf("telegram getMe failed: %s", d.redactToken(res.Description))
	}
	return res.Result, nil
}

func (d *TelegramDriver) redactToken(s string) string {
	if d.cfg.BotToken == "" {
		return s
	}
	s = strings.ReplaceAll(s, d.cfg.BotToken, "[REDACTED]")
	if esc := url.PathEscape(d.cfg.BotToken); esc != "" {
		s = strings.ReplaceAll(s, esc, "[REDACTED]")
	}
	return s
}

func (d *TelegramDriver) sanitizeErr(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %s", op, d.redactToken(err.Error()))
}

func (d *TelegramDriver) apiURL(method string) string {
	base := strings.TrimSpace(d.cfg.APIBaseURL)
	if base == "" {
		base = "https://api.telegram.org"
	}
	return strings.TrimRight(base, "/") + "/bot" + d.cfg.BotToken + "/" + method
}

func sleepBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func nextBackoff(cur, max time.Duration) time.Duration {
	cur *= 2
	if cur > max {
		return max
	}
	return cur
}

// Start runs getUpdates long-polling until ctx is canceled.
func (d *TelegramDriver) Start(ctx context.Context, onMsg func(InboundMessage), onAction func(ApprovalCallback)) error {
	var offset int64
	backoff := telegramInitialBackoff
	msgSem := make(chan struct{}, channelMaxMsgWorkers)
	for {
		if ctx.Err() != nil {
			return nil
		}
		pollURL := fmt.Sprintf("%s?timeout=25&offset=%d", d.apiURL("getUpdates"), offset)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
		if err != nil {
			return d.sanitizeErr("telegram getUpdates request", err)
		}
		resp, err := d.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return d.sanitizeErr("telegram getUpdates", err)
		}
		if resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
			resp.Body.Close()
			if !sleepBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextBackoff(backoff, telegramMaxBackoff)
			continue
		}
		var res struct {
			OK          bool   `json:"ok"`
			Description string `json:"description"`
			Result      []struct {
				UpdateID int64 `json:"update_id"`
				Message  *struct {
					MessageID int64  `json:"message_id"`
					Text      string `json:"text"`
					From      struct {
						ID        int64  `json:"id"`
						Username  string `json:"username"`
						FirstName string `json:"first_name"`
					} `json:"from"`
					Chat struct {
						ID int64 `json:"id"`
					} `json:"chat"`
				} `json:"message"`
				CallbackQuery *struct {
					ID   string `json:"id"`
					Data string `json:"data"`
					From struct {
						ID int64 `json:"id"`
					} `json:"from"`
					Message *struct {
						MessageID int64 `json:"message_id"`
						Chat      struct {
							ID int64 `json:"id"`
						} `json:"chat"`
					} `json:"message"`
				} `json:"callback_query"`
			} `json:"result"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res)
		resp.Body.Close()
		if err != nil {
			if !sleepBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextBackoff(backoff, telegramMaxBackoff)
			continue
		}
		if !res.OK {
			if !sleepBackoff(ctx, backoff) {
				return nil
			}
			backoff = nextBackoff(backoff, telegramMaxBackoff)
			continue
		}
		backoff = telegramInitialBackoff
		for _, u := range res.Result {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.Message != nil && onMsg != nil && strings.TrimSpace(u.Message.Text) != "" {
				name := u.Message.From.Username
				if name == "" {
					name = u.Message.From.FirstName
				}
				msg := InboundMessage{
					Platform:  PlatformTelegram,
					MessageID: strconv.FormatInt(u.Message.MessageID, 10),
					ChatID:    strconv.FormatInt(u.Message.Chat.ID, 10),
					UserID:    strconv.FormatInt(u.Message.From.ID, 10),
					UserName:  name,
					Text:      strings.TrimSpace(u.Message.Text),
					Timestamp: time.Now(),
				}
				if !dispatchBounded(ctx, msgSem, func() { onMsg(msg) }) {
					return nil
				}
			}
			if u.CallbackQuery != nil && onAction != nil {
				d.answerCallback(ctx, u.CallbackQuery.ID)
				parts := strings.Split(u.CallbackQuery.Data, "|")
				if len(parts) >= 3 && u.CallbackQuery.Message != nil {
					cb := ApprovalCallback{
						Platform:  PlatformTelegram,
						UserID:    strconv.FormatInt(u.CallbackQuery.From.ID, 10),
						ChatID:    strconv.FormatInt(u.CallbackQuery.Message.Chat.ID, 10),
						Action:    parts[0],
						TaskID:    parts[1],
						Scope:     parts[2],
						MessageID: strconv.FormatInt(u.CallbackQuery.Message.MessageID, 10),
					}
					if !dispatchBounded(ctx, msgSem, func() { onAction(cb) }) {
						return nil
					}
				}
			}
		}
	}
}

func (d *TelegramDriver) answerCallback(ctx context.Context, queryID string) {
	body, _ := json.Marshal(map[string]string{"callback_query_id": queryID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.apiURL("answerCallbackQuery"), bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if resp, err := d.client.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		resp.Body.Close()
	}
}

func (d *TelegramDriver) SendText(ctx context.Context, chatID, text string) (string, error) {
	return d.send(ctx, map[string]any{
		"chat_id": chatID,
		"text":    text,
	})
}

func (d *TelegramDriver) SendCard(ctx context.Context, chatID string, card OutboundCard) (string, error) {
	text := card.BodyMD
	if strings.TrimSpace(card.Title) != "" {
		text = fmt.Sprintf("%s\n\n%s", card.Title, card.BodyMD)
	}
	payload := map[string]any{
		"chat_id": chatID,
		"text":    text,
	}
	if len(card.Actions) > 0 {
		var row []map[string]string
		for _, a := range card.Actions {
			cbData := fmt.Sprintf("%s|%s|%s", a.Action, a.TaskID, a.Scope)
			if len(cbData) > telegramMaxCallbackDataBytes {
				// Telegram rejects callback_data longer than 64 UTF-8 bytes.
				// Omit oversized buttons rather than truncating task IDs.
				continue
			}
			row = append(row, map[string]string{
				"text":          a.Label,
				"callback_data": cbData,
			})
		}
		if len(row) > 0 {
			payload["reply_markup"] = map[string]any{
				"inline_keyboard": [][]map[string]string{row},
			}
		}
	}
	return d.send(ctx, payload)
}

func (d *TelegramDriver) UpdateCard(ctx context.Context, chatID, msgID string, card OutboundCard) error {
	id, err := strconv.ParseInt(msgID, 10, 64)
	if err != nil {
		return err
	}
	text := card.BodyMD
	if strings.TrimSpace(card.Title) != "" {
		text = fmt.Sprintf("%s\n\n%s", card.Title, card.BodyMD)
	}
	body, _ := json.Marshal(map[string]any{
		"chat_id":    chatID,
		"message_id": id,
		"text":       text,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.apiURL("editMessageText"), bytes.NewReader(body))
	if err != nil {
		return d.sanitizeErr("telegram editMessageText request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return d.sanitizeErr("telegram editMessageText", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("telegram editMessageText HTTP %d", resp.StatusCode)
	}
	return nil
}

func (d *TelegramDriver) send(ctx context.Context, payload map[string]any) (string, error) {
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.apiURL("sendMessage"), bytes.NewReader(body))
	if err != nil {
		return "", d.sanitizeErr("telegram sendMessage request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", d.sanitizeErr("telegram sendMessage", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, channelMaxHTTPBodyBytes))
		return "", fmt.Errorf("telegram sendMessage HTTP %d", resp.StatusCode)
	}
	var res struct {
		OK     bool `json:"ok"`
		Result struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, channelMaxHTTPBodyBytes)).Decode(&res); err != nil {
		return "", d.sanitizeErr("telegram sendMessage decode", err)
	}
	if !res.OK {
		return "", fmt.Errorf("telegram sendMessage failed")
	}
	return strconv.FormatInt(res.Result.MessageID, 10), nil
}
