package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// DefaultTelegramBaseURL is the Bot API endpoint.
const DefaultTelegramBaseURL = "https://api.telegram.org"

// telegramMaxRunes is below the Bot API's 4096-character limit.
const telegramMaxRunes = 4000

var tokenRe = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,100}$`)

// telegram sends to one chat.
type telegram struct {
	client *http.Client
	base   string
	token  string
	chat   int64
}

func newTelegram(c config.TelegramConfig, o Options) ([]Channel, error) {
	token, err := ReadSecret(c.TokenFile)
	if err != nil {
		return nil, err
	}
	if !tokenRe.MatchString(token) {
		return nil, fmt.Errorf("token in %s does not look like a bot token", c.TokenFile)
	}
	if len(c.ChatIDs) == 0 {
		return nil, errors.New("no chat ids")
	}
	client := o.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}
	base := strings.TrimRight(o.TelegramBaseURL, "/")
	if base == "" {
		base = DefaultTelegramBaseURL
	}
	var out []Channel
	for _, id := range c.ChatIDs {
		out = append(out, &telegram{client: client, base: base, token: token, chat: id})
	}
	return out, nil
}

func (t *telegram) Name() string { return "telegram:" + strconv.FormatInt(t.chat, 10) }

// Send calls sendMessage. Errors never contain the token (net/http puts the
// request URL into its errors).
func (t *telegram) Send(ctx context.Context, m Message) error {
	text := m.Body
	if utf8.RuneCountInString(text) > telegramMaxRunes {
		text = string([]rune(text)[:telegramMaxRunes]) + "…"
	}
	payload, err := json.Marshal(map[string]any{
		"chat_id": t.chat, "text": text, "disable_web_page_preview": true,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+"/bot"+t.token+"/sendMessage", bytes.NewReader(payload))
	if err != nil {
		return t.redact(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return t.redact(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var r struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(body, &r)
	if resp.StatusCode != http.StatusOK || !r.OK {
		desc := r.Description
		if desc == "" {
			desc = http.StatusText(resp.StatusCode)
		}
		return t.redact(fmt.Errorf("telegram: HTTP %d: %s", resp.StatusCode, desc))
	}
	return nil
}

func (t *telegram) redact(err error) error {
	return errors.New(strings.ReplaceAll(err.Error(), t.token, "<token>"))
}
