package ops

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/models"
)

const (
	SMTPNotConfiguredMessage = "SMTP is not configured"
	SMTPSendFailedMessage    = "Could not send the transcript email"
	SMTPTimeoutSeconds       = 20
	TranscriptMaxMessages    = 500
)

var (
	ErrSMTPNotConfigured    = errors.New(SMTPNotConfiguredMessage)
	ErrTranscriptSendFailed = errors.New(SMTPSendFailedMessage)
)

// SMTPConfig holds resolved SMTP settings.
type SMTPConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	Sender   string
	UseTLS   bool
}

// Configured reports whether host and sender are set.
func (c SMTPConfig) Configured() bool {
	return strings.TrimSpace(c.Host) != "" && strings.TrimSpace(c.Sender) != ""
}

// SMTPConfigFromConfig reads SMTP settings from the application config.
func SMTPConfigFromConfig(cfg *config.Config) SMTPConfig {
	if cfg == nil {
		return SMTPConfig{Port: 587}
	}
	port := cfg.SMTPPort
	if port == 0 {
		port = 587
	}
	user := strings.TrimSpace(cfg.SMTPUser)
	sender := strings.TrimSpace(cfg.SMTPFrom)
	if sender == "" {
		sender = user
	}
	return SMTPConfig{
		Host:     strings.TrimSpace(cfg.SMTPHost),
		Port:     port,
		User:     user,
		Password: cfg.SMTPPassword,
		Sender:   sender,
		UseTLS:   cfg.SMTPUseTLS,
	}
}

// SMTPIsConfigured reports whether SMTP is configured.
func SMTPIsConfigured(cfg *config.Config) bool {
	return SMTPConfigFromConfig(cfg).Configured()
}

func formatPythonISO(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	nanos := t.Nanosecond()
	if nanos != 0 {
		micros := nanos / 1000
		base += fmt.Sprintf(".%06d", micros)
	}
	_, offset := t.Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	hours := offset / 3600
	minutes := (offset % 3600) / 60
	return fmt.Sprintf("%s%s%02d:%02d", base, sign, hours, minutes)
}

// RenderTranscript renders the plain-text transcript body.
func RenderTranscript(agentName, sessionPublicID string, messages []models.ChatMessage, createdAt *time.Time, contactName string) string {
	title := "Basjoo"
	if strings.TrimSpace(agentName) != "" {
		title = strings.TrimSpace(agentName)
	}
	lines := make([]string, 0, len(messages)*2+8)
	lines = append(lines, fmt.Sprintf("%s — conversation transcript", title))
	lines = append(lines, fmt.Sprintf("Session: %s", sessionPublicID))
	if createdAt != nil {
		lines = append(lines, fmt.Sprintf("Started: %s", formatPythonISO(*createdAt)))
	}
	if contactName != "" {
		lines = append(lines, fmt.Sprintf("Visitor: %s", contactName))
	}
	lines = append(lines, "")
	lines = append(lines, strings.Repeat("-", 60))
	lines = append(lines, "")

	count := 0
	for _, message := range messages {
		if count >= TranscriptMaxMessages {
			break
		}
		role := message.Role
		if role == "" {
			role = "user"
		}
		var label string
		switch role {
		case "assistant":
			if message.SenderType != nil && *message.SenderType == "human" {
				label = "Operator"
			} else {
				label = title
			}
		case "user":
			if contactName != "" {
				label = contactName
			} else {
				label = "Visitor"
			}
		default:
			label = "System"
		}
		prefix := ""
		if !message.CreatedAt.IsZero() {
			prefix = fmt.Sprintf("[%s] ", formatPythonISO(message.CreatedAt.Time))
		}
		lines = append(lines, fmt.Sprintf("%s%s: %s", prefix, label, message.Content))
		lines = append(lines, "")
		count++
	}
	if count == 0 {
		lines = append(lines, "(no messages)")
	}
	body := strings.Join(lines, "\n")
	body = strings.TrimRightFunc(body, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f'
	})
	return body + "\n"
}

func isASCII(value string) bool {
	for _, r := range value {
		if r > 127 {
			return false
		}
	}
	return true
}

func encodeMailHeader(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	if isASCII(value) {
		return value
	}
	return mime.BEncoding.Encode("utf-8", value)
}

func wrapBase64(value string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(value))
	if encoded == "" {
		return ""
	}
	var b strings.Builder
	for len(encoded) > 76 {
		b.WriteString(encoded[:76])
		b.WriteString("\r\n")
		encoded = encoded[76:]
	}
	b.WriteString(encoded)
	b.WriteString("\r\n")
	return b.String()
}

func buildTranscriptMessage(smtpCfg SMTPConfig, recipient, subject, body string) string {
	recipient = strings.ReplaceAll(strings.ReplaceAll(recipient, "\r", " "), "\n", " ")
	senderHeader := strings.ReplaceAll(strings.ReplaceAll(smtpCfg.Sender, "\r", " "), "\n", " ")
	encodedBody := strings.ReplaceAll(body, "\r\n", "\n")
	encodedBody = strings.ReplaceAll(encodedBody, "\n", "\r\n")
	headers := []string{
		"From: " + senderHeader,
		"To: " + recipient,
		"Subject: " + encodeMailHeader(subject),
		"MIME-Version: 1.0",
		`Content-Type: text/plain; charset="utf-8"`,
		"Content-Transfer-Encoding: 8bit",
	}
	return strings.Join(headers, "\r\n") + "\r\n\r\n" + encodedBody
}

func envelopeAddress(value string) string {
	parsed, err := mail.ParseAddress(strings.TrimSpace(value))
	if err == nil && parsed.Address != "" {
		return parsed.Address
	}
	return strings.TrimSpace(value)
}

type deadlineConn struct {
	net.Conn
	timeout time.Duration
}

func (c *deadlineConn) Read(b []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(b)
}

func (c *deadlineConn) Write(b []byte) (int, error) {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(b)
}

type plainAuth struct {
	username string
	password string
}

func (a *plainAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.username + "\x00" + a.password), nil
}

func (a *plainAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected auth challenge")
	}
	return nil, nil
}

func sendSMTPMessage(smtpCfg SMTPConfig, recipient, message string) error {
	timeout := time.Duration(SMTPTimeoutSeconds) * time.Second
	address := net.JoinHostPort(smtpCfg.Host, strconv.Itoa(smtpCfg.Port))
	rawConn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		return err
	}
	conn := &deadlineConn{Conn: rawConn, timeout: timeout}
	client, err := smtp.NewClient(conn, smtpCfg.Host)
	if err != nil {
		_ = rawConn.Close()
		return err
	}
	defer client.Close()
	if err := client.Hello("localhost"); err != nil {
		return err
	}
	if smtpCfg.UseTLS {
		if err := client.StartTLS(&tls.Config{ServerName: smtpCfg.Host}); err != nil {
			return err
		}
	}
	if smtpCfg.User != "" {
		if err := client.Auth(&plainAuth{username: smtpCfg.User, password: smtpCfg.Password}); err != nil {
			return err
		}
	}
	if err := client.Mail(envelopeAddress(smtpCfg.Sender)); err != nil {
		return err
	}
	if err := client.Rcpt(envelopeAddress(recipient)); err != nil {
		return err
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := bytes.NewBufferString(message).WriteTo(writer); err != nil {
		_ = writer.Close()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	_ = client.Quit()
	return nil
}

// SendTranscriptEmail sends one plain-text mail or returns a typed sentinel.
func SendTranscriptEmail(ctx context.Context, cfg *config.Config, recipient, subject, body string) error {
	if strings.TrimSpace(recipient) == "" {
		return fmt.Errorf("%w: No recipient address for this session", ErrTranscriptSendFailed)
	}
	smtpCfg := SMTPConfigFromConfig(cfg)
	if !smtpCfg.Configured() {
		return ErrSMTPNotConfigured
	}
	recipient = strings.TrimSpace(recipient)
	message := buildTranscriptMessage(smtpCfg, recipient, subject, body)

	result := make(chan error, 1)
	go func() {
		result <- sendSMTPMessage(smtpCfg, recipient, message)
	}()
	select {
	case err := <-result:
		if err != nil {
			return fmt.Errorf("%w: %v", ErrTranscriptSendFailed, err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %v", ErrTranscriptSendFailed, ctx.Err())
	}
}
