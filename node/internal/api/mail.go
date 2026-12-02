package api

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/vision"
)

// Mailer sends one plain-text message. The host uses it for email
// confirmation codes and invitations; with none configured, email is simply
// not offered.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
}

// sesMailer sends through Amazon SES with the container's own role (or keys
// in the environment), signed by hand: the image has no SDK and no shell.
type sesMailer struct {
	region, from string
	creds        *vision.CredentialSource
	http         *http.Client
}

// MailerFromEnv returns an SES sender when LAMDIS_MAIL_FROM and a region are
// set, else nil.
func MailerFromEnv() Mailer {
	from := strings.TrimSpace(os.Getenv("LAMDIS_MAIL_FROM"))
	region := strings.TrimSpace(os.Getenv("AWS_REGION"))
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	if from == "" || region == "" {
		return nil
	}
	return &sesMailer{region: region, from: from, creds: &vision.CredentialSource{}, http: &http.Client{Timeout: 15 * time.Second}}
}

func (s *sesMailer) Send(ctx context.Context, to, subject, body string) error {
	creds, err := s.creds.Get(ctx)
	if err != nil {
		return fmt.Errorf("mail: no credentials: %w", err)
	}
	form := url.Values{}
	form.Set("Action", "SendEmail")
	form.Set("Version", "2010-12-01")
	form.Set("Source", s.from)
	form.Set("Destination.ToAddresses.member.1", to)
	form.Set("Message.Subject.Data", subject)
	form.Set("Message.Body.Text.Data", body)
	payload := []byte(form.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://email."+s.region+".amazonaws.com/", strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	vision.SignV4(req, payload, creds, s.region, "ses", time.Now())
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("mail: ses returned %d", resp.StatusCode)
	}
	return nil
}

// Outgoing is one email with attachments, sent as the claims desk.
type Outgoing struct {
	FromName string
	From     string
	ReplyTo  string
	To       []string
	CC       []string
	Subject  string
	Body     string
	Files    []OutFile
}

// OutFile is one attachment.
type OutFile struct {
	Name string
	Type string
	Data []byte
}

// RawSender sends a full message. sesMailer is one; tests use their own.
type RawSender interface {
	SendRaw(ctx context.Context, m Outgoing) (string, error)
}

// BuildMIME writes the message as RFC 5322 with a multipart body.
func BuildMIME(m Outgoing, boundary string) []byte {
	var b strings.Builder
	from := m.From
	if m.FromName != "" {
		from = mime.QEncoding.Encode("utf-8", m.FromName) + " <" + m.From + ">"
	}
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(m.To, ", "))
	if len(m.CC) > 0 {
		fmt.Fprintf(&b, "Cc: %s\r\n", strings.Join(m.CC, ", "))
	}
	if m.ReplyTo != "" {
		fmt.Fprintf(&b, "Reply-To: %s\r\n", m.ReplyTo)
	}
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", m.Subject))
	b.WriteString("MIME-Version: 1.0\r\n")
	fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=\"%s\"\r\n\r\n", boundary)
	fmt.Fprintf(&b, "--%s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n%s\r\n", boundary, wrap76(base64.StdEncoding.EncodeToString([]byte(m.Body))))
	for _, f := range m.Files {
		name := strings.NewReplacer("\"", "", "\r", "", "\n", "").Replace(f.Name)
		typ := f.Type
		if typ == "" {
			typ = "application/octet-stream"
		}
		fmt.Fprintf(&b, "--%s\r\nContent-Type: %s; name=\"%s\"\r\nContent-Disposition: attachment; filename=\"%s\"\r\nContent-Transfer-Encoding: base64\r\n\r\n%s\r\n", boundary, typ, name, name, wrap76(base64.StdEncoding.EncodeToString(f.Data)))
	}
	fmt.Fprintf(&b, "--%s--\r\n", boundary)
	return []byte(b.String())
}

func wrap76(s string) string {
	var b strings.Builder
	for len(s) > 76 {
		b.WriteString(s[:76] + "\r\n")
		s = s[76:]
	}
	b.WriteString(s)
	return b.String()
}

// SendRaw sends through SES SendRawEmail and returns its message id.
func (s *sesMailer) SendRaw(ctx context.Context, m Outgoing) (string, error) {
	creds, err := s.creds.Get(ctx)
	if err != nil {
		return "", fmt.Errorf("mail: no credentials: %w", err)
	}
	raw := BuildMIME(m, "lamdis-"+fmt.Sprint(time.Now().UnixNano()))
	form := url.Values{}
	form.Set("Action", "SendRawEmail")
	form.Set("Version", "2010-12-01")
	form.Set("RawMessage.Data", base64.StdEncoding.EncodeToString(raw))
	payload := []byte(form.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://email."+s.region+".amazonaws.com/", strings.NewReader(string(payload)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	vision.SignV4(req, payload, creds, s.region, "ses", time.Now())
	resp, err := s.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("mail: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("mail: ses returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 300)])))
	}
	id := ""
	if i, j := strings.Index(string(body), "<MessageId>"), strings.Index(string(body), "</MessageId>"); i >= 0 && j > i {
		id = string(body)[i+len("<MessageId>") : j]
	}
	return id, nil
}
