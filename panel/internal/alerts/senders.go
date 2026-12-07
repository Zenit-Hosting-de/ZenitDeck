package alerts

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// ---------------------------------------------------------------- Discord

// DiscordSender posts an embed to a Discord webhook.
type DiscordSender struct {
	cfg    Config
	client *http.Client
}

// Embed colors per severity / resolved.
var discordColors = map[string]int{
	SeverityInfo:     0x1E88E5,
	SeverityWarning:  0xFB8C00,
	SeverityCritical: 0xE53935,
	MsgResolved:      0x43A047,
}

type discordEmbed struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	URL         string `json:"url,omitempty"`
	Color       int    `json:"color"`
	Timestamp   string `json:"timestamp,omitempty"`
}

type discordPayload struct {
	Username string         `json:"username"`
	Content  string         `json:"content"`
	Embeds   []discordEmbed `json:"embeds"`
	// Never ping anyone, whatever the text contains (e.g. "@everyone" in a
	// unit name reported by an agent).
	AllowedMentions struct {
		Parse []string `json:"parse"`
	} `json:"allowed_mentions"`
}

// Send implements Sender.
func (s *DiscordSender) Send(ctx context.Context, ch Channel, msg Message) error {
	if err := ValidateDiscordWebhook(ch.Secret, s.cfg); err != nil {
		return permanent("discord: stored webhook URL is not allowed: %v", err)
	}
	color := discordColors[msg.Severity]
	if msg.Kind == MsgResolved {
		color = discordColors[MsgResolved]
	}
	p := discordPayload{Username: "ZenitDeck", Embeds: []discordEmbed{{
		Title: msg.Title, Description: msg.Body, Color: color,
	}}}
	if strings.HasPrefix(msg.Link, "https://") || strings.HasPrefix(msg.Link, "http://") {
		p.Embeds[0].URL = msg.Link
	}
	if !msg.Time.IsZero() {
		p.Embeds[0].Timestamp = msg.Time.UTC().Format(time.RFC3339)
	}
	p.AllowedMentions.Parse = []string{}
	body, err := json.Marshal(p)
	if err != nil {
		return permanent("discord: encode message: %v", err)
	}
	respBody, err := postJSON(ctx, s.client, ch.Secret, body, "discord")
	var se *SendError
	if errors.As(err, &se) && se.RetryAfter == 0 && !se.Permanent && len(respBody) > 0 {
		// Discord reports the delay in the body too (seconds, float).
		var r struct {
			RetryAfter float64 `json:"retry_after"`
		}
		if json.Unmarshal(respBody, &r) == nil && r.RetryAfter > 0 && r.RetryAfter < 86400 {
			se.RetryAfter = time.Duration(r.RetryAfter * float64(time.Second))
		}
	}
	return err
}

// ---------------------------------------------------------------- Telegram

// TelegramSender sends a plain text message via the Bot API (no parse mode,
// so no markup needs escaping; the text is sanitized and length limited).
type TelegramSender struct {
	cfg    Config
	client *http.Client
}

// Send implements Sender.
func (s *TelegramSender) Send(ctx context.Context, ch Channel, msg Message) error {
	if !telegramTokenRe.MatchString(ch.Secret) {
		return permanent("telegram: stored bot token has an invalid format")
	}
	if ch.Telegram == nil || !telegramChatRe.MatchString(ch.Telegram.ChatID) {
		return permanent("telegram: invalid chat id")
	}
	text := msg.Title
	if msg.Body != "" {
		text += "\n\n" + msg.Body
	}
	body, err := json.Marshal(map[string]any{
		"chat_id":                  ch.Telegram.ChatID,
		"text":                     truncateRunes(text, 4096),
		"disable_web_page_preview": true,
	})
	if err != nil {
		return permanent("telegram: encode message: %v", err)
	}
	target := strings.TrimRight(s.cfg.Telegram.APIBaseURL, "/") + "/bot" + ch.Secret + "/sendMessage"
	respBody, err := postJSON(ctx, s.client, target, body, "telegram")
	var r struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	decoded := json.Unmarshal(respBody, &r) == nil
	var se *SendError
	if errors.As(err, &se) {
		if decoded && r.Description != "" {
			se.Err = fmt.Errorf("%w: %s", se.Err, truncateRunes(sanitize(r.Description, false), 200))
		}
		if se.RetryAfter == 0 && decoded && r.Parameters.RetryAfter > 0 {
			se.RetryAfter = time.Duration(r.Parameters.RetryAfter) * time.Second
		}
		return se
	}
	if err != nil {
		return err
	}
	if !decoded || !r.OK {
		return permanent("telegram: unexpected response")
	}
	return nil
}

// ---------------------------------------------------------------- SMTP

// SMTPSender sends plain text mail with STARTTLS (mandatory) or implicit TLS.
type SMTPSender struct {
	cfg     Config
	rootCAs *x509.CertPool
}

// Send implements Sender.
func (s *SMTPSender) Send(ctx context.Context, ch Channel, msg Message) error {
	st := ch.SMTP
	if st == nil {
		return permanent("smtp: missing configuration")
	}
	from, err := mail.ParseAddress(st.From)
	if err != nil {
		return permanent("smtp: invalid sender address")
	}
	to := make([]*mail.Address, 0, len(st.To))
	for _, raw := range st.To {
		a, err := mail.ParseAddress(raw)
		if err != nil {
			return permanent("smtp: invalid recipient address")
		}
		to = append(to, a)
	}
	if len(to) == 0 {
		return permanent("smtp: no recipients")
	}
	data, err := buildMail(from, to, msg)
	if err != nil {
		return permanent("smtp: build message: %v", err)
	}

	ctx, cancel := context.WithTimeout(ctx, s.cfg.SMTP.Timeout.Duration)
	defer cancel()
	addr := net.JoinHostPort(st.Host, strconv.Itoa(st.Port))
	tlsCfg := &tls.Config{ServerName: st.Host, MinVersion: tls.VersionTLS12, RootCAs: s.rootCAs}
	dialer := &net.Dialer{Timeout: s.cfg.SMTP.DialTimeout.Duration}
	var conn net.Conn
	switch st.Security {
	case SMTPTLS:
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	case SMTPStartTLS:
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	default:
		return permanent("smtp: unsupported security mode")
	}
	if err != nil {
		return &SendError{Err: fmt.Errorf("smtp: connect %s: %s", addr, httpErrorText(err))}
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer conn.Close()

	c, err := smtp.NewClient(conn, st.Host)
	if err != nil {
		return smtpError("greeting", err)
	}
	defer c.Close()
	helo := s.cfg.SMTP.HeloName
	if helo == "" {
		helo = "localhost"
	}
	if err := c.Hello(helo); err != nil {
		return smtpError("EHLO", err)
	}
	if st.Security == SMTPStartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return permanent("smtp: server does not offer STARTTLS")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return smtpError("STARTTLS", err)
		}
	}
	if st.Username != "" {
		if ok, _ := c.Extension("AUTH"); !ok {
			return permanent("smtp: server does not offer authentication")
		}
		if err := c.Auth(smtp.PlainAuth("", st.Username, ch.Secret, st.Host)); err != nil {
			return smtpError("AUTH", err)
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return smtpError("MAIL FROM", err)
	}
	for _, a := range to {
		if err := c.Rcpt(a.Address); err != nil {
			return smtpError("RCPT TO", err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return smtpError("DATA", err)
	}
	if _, err := w.Write(data); err != nil {
		return smtpError("DATA", err)
	}
	if err := w.Close(); err != nil {
		return smtpError("DATA", err)
	}
	_ = c.Quit()
	return nil
}

// smtpError classifies SMTP replies: 5xx are permanent, everything else
// (4xx, network) is retried.
func smtpError(stage string, err error) error {
	var tp *textproto.Error
	if errors.As(err, &tp) {
		e := fmt.Errorf("smtp: %s: %d %s", stage, tp.Code, truncateRunes(sanitize(tp.Msg, false), 200))
		return &SendError{Err: e, Permanent: tp.Code >= 500}
	}
	return &SendError{Err: fmt.Errorf("smtp: %s: %s", stage, httpErrorText(err))}
}

// buildMail renders an RFC 5322 message (CRLF line endings, quoted-printable body).
func buildMail(from *mail.Address, to []*mail.Address, msg Message) ([]byte, error) {
	var b bytes.Buffer
	hdr := func(k, v string) {
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(v)
		b.WriteString("\r\n")
	}
	tos := make([]string, len(to))
	for i, a := range to {
		tos[i] = a.String()
	}
	hdr("From", from.String())
	hdr("To", strings.Join(tos, ", "))
	hdr("Subject", mime.QEncoding.Encode("utf-8", sanitize(msg.Title, false)))
	t := msg.Time
	if t.IsZero() {
		t = time.Now()
	}
	hdr("Date", t.Format(time.RFC1123Z))
	hdr("Message-ID", messageID(from.Address))
	hdr("MIME-Version", "1.0")
	hdr("Content-Type", "text/plain; charset=utf-8")
	hdr("Content-Transfer-Encoding", "quoted-printable")
	hdr("Auto-Submitted", "auto-generated")
	if msg.Severity != "" {
		hdr("X-ZenitDeck-Severity", msg.Severity)
	}
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	body := strings.ReplaceAll(sanitize(msg.Body, true), "\n", "\r\n")
	if _, err := qp.Write([]byte(body + "\r\n")); err != nil {
		return nil, err
	}
	if err := qp.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func messageID(from string) string {
	domain := "zenitdeck.invalid"
	if i := strings.LastIndexByte(from, '@'); i >= 0 && i+1 < len(from) {
		domain = from[i+1:]
	}
	var r [12]byte
	_, _ = rand.Read(r[:])
	return "<" + hex.EncodeToString(r[:]) + "." + strconv.FormatInt(time.Now().UnixNano(), 36) + "@" + domain + ">"
}
