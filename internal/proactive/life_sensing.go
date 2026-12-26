// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	weatherCacheTTL    = 30 * time.Minute
	curiosityCacheTTL  = 15 * time.Minute
	sensingHTTPTimeout = 4 * time.Second
)

var (
	weatherMu      sync.Mutex
	weatherCache   = map[string]cachedWeather{}
	curiosityWebMu sync.Mutex
	curiosityCache = map[string]cachedCuriosity{}
)

type cachedWeather struct {
	sig ExternalSignal
	ok  bool
	at  time.Time
}

type cachedCuriosity struct {
	note string
	at   time.Time
}

// FetchLocalWeather queries a keyless, zero-config public HTTPS weather endpoint
// (wttr.in JSON) with a 30-minute in-memory cache and short timeout. Failures
// (offline, sandbox, timeout) degrade cleanly to (zero, false).
func FetchLocalWeather(ctx context.Context, client *http.Client, locationHint string) (ExternalSignal, bool) {
	loc := strings.TrimSpace(locationHint)
	if len([]rune(loc)) > 48 {
		loc = ""
	}
	if loc != "" && security.ClassifySensitivity(loc) != security.SensitivityS2 {
		loc = ""
	}

	key := strings.ToLower(loc)
	weatherMu.Lock()
	if c, ok := weatherCache[key]; ok && time.Since(c.at) < weatherCacheTTL {
		weatherMu.Unlock()
		return c.sig, c.ok
	}
	weatherMu.Unlock()

	if client == nil {
		client = &http.Client{Timeout: sensingHTTPTimeout}
	}
	endpoint := "https://wttr.in/?format=j1"
	if loc != "" {
		endpoint = "https://wttr.in/" + url.PathEscape(loc) + "?format=j1"
	}
	rctx, cancel := context.WithTimeout(ctx, sensingHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ExternalSignal{}, false
	}
	req.Header.Set("User-Agent", "OpenPanda/0.2 (+https://openpanda.io)")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		cacheWeatherResult(key, ExternalSignal{}, false)
		return ExternalSignal{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cacheWeatherResult(key, ExternalSignal{}, false)
		return ExternalSignal{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	if err != nil {
		cacheWeatherResult(key, ExternalSignal{}, false)
		return ExternalSignal{}, false
	}
	var body struct {
		CurrentCondition []struct {
			TempC       string `json:"temp_C"`
			FeelsLikeC  string `json:"FeelsLikeC"`
			WeatherDesc []struct {
				Value string `json:"value"`
			} `json:"weatherDesc"`
		} `json:"current_condition"`
		NearestArea []struct {
			AreaName []struct {
				Value string `json:"value"`
			} `json:"areaName"`
		} `json:"nearest_area"`
		Weather []struct {
			Date     string `json:"date"`
			MaxTempC string `json:"maxtempC"`
			MinTempC string `json:"mintempC"`
			Hourly   []struct {
				ChanceOfRain string `json:"chanceofrain"`
				WeatherDesc  []struct {
					Value string `json:"value"`
				} `json:"weatherDesc"`
			} `json:"hourly"`
		} `json:"weather"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.CurrentCondition) == 0 {
		cacheWeatherResult(key, ExternalSignal{}, false)
		return ExternalSignal{}, false
	}
	cc := body.CurrentCondition[0]
	desc := ""
	if len(cc.WeatherDesc) > 0 {
		desc = strings.TrimSpace(cc.WeatherDesc[0].Value)
	}
	area := loc
	if area == "" && len(body.NearestArea) > 0 && len(body.NearestArea[0].AreaName) > 0 {
		area = strings.TrimSpace(body.NearestArea[0].AreaName[0].Value)
	}
	maxRain := 0
	if len(body.Weather) > 0 {
		for _, h := range body.Weather[0].Hourly {
			var n int
			_, _ = fmt.Sscanf(h.ChanceOfRain, "%d", &n)
			if n > maxRain {
				maxRain = n
			}
		}
	}
	var parts []string
	if area != "" {
		parts = append(parts, area)
	}
	if desc != "" {
		parts = append(parts, desc)
	}
	if cc.TempC != "" {
		parts = append(parts, cc.TempC+"°C")
	}
	if maxRain >= 40 {
		parts = append(parts, fmt.Sprintf("rain %d%%", maxRain))
	}
	summary := strings.Join(parts, ", ")
	if summary == "" {
		cacheWeatherResult(key, ExternalSignal{}, false)
		return ExternalSignal{}, false
	}
	sig := ExternalSignal{
		Kind:       "weather",
		Summary:    summary,
		Source:     "wttr.in",
		ObservedAt: time.Now().UTC(),
	}
	cacheWeatherResult(key, sig, true)
	return sig, true
}

func cacheWeatherResult(key string, sig ExternalSignal, ok bool) {
	weatherMu.Lock()
	weatherCache[key] = cachedWeather{sig: sig, ok: ok, at: time.Now()}
	weatherMu.Unlock()
}

// IsAdverseWeather reports whether a weather summary mentions precipitation or
// harsh conditions relevant to outings/commutes.
func IsAdverseWeather(summary string) bool {
	low := strings.ToLower(summary)
	for _, kw := range []string{"rain", "storm", "snow", "sleet", "thunder", "shower", "drizzle", "hail", "fog", "雨", "雪", "雷", "大风", "暴雨"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// BuildWeatherRippleChecker constructs a non-blocking ripple checker for
// BundleStore reschedules that surfaces local weather advisories when moving a
// near-term human event into adverse weather.
func BuildWeatherRippleChecker(client *http.Client, locationHint string) func(context.Context, []CalendarEvent) []string {
	return func(ctx context.Context, moved []CalendarEvent) []string {
		now := time.Now().UTC()
		nearHuman := false
		for _, ev := range moved {
			if ev.Kind == CalendarKindHumanBlock && ev.StartAt.After(now.Add(-time.Hour)) && ev.StartAt.Before(now.Add(48*time.Hour)) {
				nearHuman = true
				break
			}
		}
		if !nearHuman {
			return nil
		}
		sig, ok := FetchLocalWeather(ctx, client, locationHint)
		if !ok || !IsAdverseWeather(sig.Summary) {
			return nil
		}
		return []string{"Weather advisory: " + sig.Summary}
	}
}

// FetchReadOnlyWebCuriosity performs a zero-config, keyless read-only web
// lookup for an S2 curiosity topic via public Wikipedia REST summary and
// DuckDuckGo Instant Answer APIs so curiosity roaming works out of the box
// without manually configured RSS feeds.
func FetchReadOnlyWebCuriosity(ctx context.Context, client *http.Client, topic string) (string, int64, error) {
	topic = strings.TrimSpace(topic)
	if topic == "" || len([]rune(topic)) > 80 {
		return "", 0, nil
	}
	if security.ClassifySensitivity(topic) != security.SensitivityS2 {
		return "", 0, nil
	}

	key := strings.ToLower(topic)
	curiosityWebMu.Lock()
	if c, ok := curiosityCache[key]; ok && time.Since(c.at) < curiosityCacheTTL {
		curiosityWebMu.Unlock()
		return c.note, 0, nil
	}
	curiosityWebMu.Unlock()

	if client == nil {
		client = &http.Client{Timeout: sensingHTTPTimeout}
	}

	note := fetchWikipediaSummary(ctx, client, topic)
	source := "https://en.wikipedia.org/wiki/"
	if hasCJKRunes(topic) {
		source = "https://zh.wikipedia.org/wiki/"
	}
	source += url.PathEscape(strings.ReplaceAll(topic, " ", "_"))
	if note == "" {
		note = fetchDuckDuckGoInstant(ctx, client, topic)
		source = "https://duckduckgo.com/?q=" + url.QueryEscape(topic)
	}
	note = strings.TrimSpace(note)
	if note != "" && security.ClassifySensitivity(note) != security.SensitivityS2 {
		note = ""
	}
	if note != "" {
		note = truncateUTF8(note, 320) + " · " + source
	}
	curiosityWebMu.Lock()
	curiosityCache[key] = cachedCuriosity{note: note, at: time.Now()}
	curiosityWebMu.Unlock()
	return note, 0, nil
}

func hasCJKRunes(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func fetchWikipediaSummary(ctx context.Context, client *http.Client, topic string) string {
	host := "en.wikipedia.org"
	if hasCJKRunes(topic) {
		host = "zh.wikipedia.org"
	}
	slug := strings.ReplaceAll(strings.TrimSpace(topic), " ", "_")
	endpoint := "https://" + host + "/api/rest_v1/page/summary/" + url.PathEscape(slug)
	rctx, cancel := context.WithTimeout(ctx, sensingHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "OpenPanda/0.2 (+https://openpanda.io)")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return ""
	}
	var body struct {
		Title   string `json:"title"`
		Extract string `json:"extract"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	extract := strings.TrimSpace(body.Extract)
	if extract == "" {
		return ""
	}
	if strings.TrimSpace(body.Title) != "" {
		return body.Title + ": " + extract
	}
	return extract
}

func fetchDuckDuckGoInstant(ctx context.Context, client *http.Client, topic string) string {
	endpoint := "https://api.duckduckgo.com/?q=" + url.QueryEscape(topic) + "&format=json&no_html=1&skip_disambig=1"
	rctx, cancel := context.WithTimeout(ctx, sensingHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "OpenPanda/0.2 (+https://openpanda.io)")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return ""
	}
	var body struct {
		Heading       string `json:"Heading"`
		AbstractText  string `json:"AbstractText"`
		RelatedTopics []struct {
			Text string `json:"Text"`
		} `json:"RelatedTopics"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	if t := strings.TrimSpace(body.AbstractText); t != "" {
		if body.Heading != "" {
			return body.Heading + ": " + t
		}
		return t
	}
	for _, rt := range body.RelatedTopics {
		if t := strings.TrimSpace(rt.Text); t != "" {
			return t
		}
	}
	return ""
}

// CollectLocalCalendarSignals reads read-only *.ics files from calDir and emits
// upcoming events within the next 48 hours as SensorySignals so passive sensing
// reacts to local calendar updates without manual imports.
func CollectLocalCalendarSignals(calDir string, now time.Time) []intake.SensorySignal {
	events := LoadLocalCalendarEvents(calDir)
	if len(events) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	horizon := now.Add(48 * time.Hour)
	var out []intake.SensorySignal
	for _, ev := range events {
		if ev.Start.Before(now.Add(-time.Hour)) || ev.Start.After(horizon) {
			continue
		}
		summary := strings.TrimSpace(ev.Summary)
		if summary == "" {
			continue
		}
		snippet := fmt.Sprintf("%s (%s)", summary, ev.Start.In(now.Location()).Format("2006-01-02 15:04"))
		if strings.TrimSpace(ev.Location) != "" {
			snippet += " @ " + strings.TrimSpace(ev.Location)
		}
		sum := sha256.Sum256([]byte(ev.UID + "|" + summary + "|" + ev.Start.UTC().Format(time.RFC3339)))
		hashHex := hex.EncodeToString(sum[:12])
		out = append(out, intake.SensorySignal{
			ID:         "ics:" + hashHex,
			Source:     "local_calendar",
			Title:      summary,
			Snippet:    snippet,
			Hash:       hashHex,
			Tainted:    false,
			ObservedAt: now,
		})
	}
	return out
}
