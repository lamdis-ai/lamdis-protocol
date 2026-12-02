// Package inbound reads email that people forward into a workspace.
//
// Amazon SES receives the mail for the inbound domain and writes each raw
// message to S3; the host reads them from there (see api/inbound.go). This
// package only turns a raw RFC 5322 message into what a channel needs: who
// it is from, the subject, readable text, and the attachments.
package inbound

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strings"
)

// Attachment is one file that came with the message.
type Attachment struct {
	Name string
	Type string
	Data []byte
}

// Message is what a channel needs from an email.
type Message struct {
	From        string // the bare address, lowercased
	FromName    string
	Subject     string
	Date        string
	Text        string
	Attachments []Attachment
	// Recipients are every address the message was for: To, Cc, and the
	// envelope recipients SES and the forwarding servers recorded, which is
	// where an automatically forwarded message keeps its real destination.
	Recipients []string
	// Clean is false when SES marked the message as spam or a virus, or the
	// sender failed SPF and DKIM both.
	Clean bool
}

const (
	maxParts      = 40
	maxAttachment = 20 << 20
	maxText       = 12000
)

var decoder = &mime.WordDecoder{CharsetReader: func(charset string, r io.Reader) (io.Reader, error) { return r, nil }}

// Parse reads a raw message.
func Parse(raw []byte) (*Message, error) {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("inbound: not an email: %w", err)
	}
	h := m.Header
	out := &Message{Date: h.Get("Date"), Clean: true}
	if s, err := decoder.DecodeHeader(h.Get("Subject")); err == nil {
		out.Subject = strings.TrimSpace(s)
	} else {
		out.Subject = strings.TrimSpace(h.Get("Subject"))
	}
	if a, err := mail.ParseAddress(h.Get("From")); err == nil {
		out.From = strings.ToLower(a.Address)
		out.FromName = a.Name
	}
	seen := map[string]bool{}
	add := func(addr string) {
		addr = strings.ToLower(strings.Trim(strings.TrimSpace(addr), "<>"))
		if addr != "" && strings.Contains(addr, "@") && !seen[addr] {
			seen[addr] = true
			out.Recipients = append(out.Recipients, addr)
		}
	}
	for _, k := range []string{"To", "Cc", "Delivered-To", "X-Original-To", "X-Forwarded-To"} {
		for _, v := range h[k] {
			if list, err := mail.ParseAddressList(v); err == nil {
				for _, a := range list {
					add(a.Address)
				}
			} else {
				add(v)
			}
		}
	}
	for _, v := range h["Received"] {
		for _, mm := range receivedFor.FindAllStringSubmatch(v, -1) {
			add(mm[1])
		}
	}
	for _, k := range []string{"X-Ses-Spam-Verdict", "X-Ses-Virus-Verdict"} {
		if v := strings.ToUpper(strings.TrimSpace(h.Get(k))); v != "" && v != "PASS" && v != "GRAY" {
			out.Clean = false
		}
	}
	if spf, dkim := strings.ToUpper(h.Get("X-Ses-Receipt-Spf")), strings.ToUpper(h.Get("X-Ses-Receipt-Dkim")); spf == "FAIL" && dkim == "FAIL" {
		out.Clean = false
	}
	var plain, html []string
	parts := 0
	var walk func(ctype, enc, disp string, body io.Reader) error
	walk = func(ctype, enc, disp string, body io.Reader) error {
		parts++
		if parts > maxParts {
			return nil
		}
		mt, params, err := mime.ParseMediaType(ctype)
		if err != nil {
			mt = "text/plain"
		}
		if strings.HasPrefix(mt, "multipart/") {
			mr := multipart.NewReader(body, params["boundary"])
			for {
				p, err := mr.NextPart()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return nil // a broken part ends the message, not the delivery
				}
				if err := walk(p.Header.Get("Content-Type"), p.Header.Get("Content-Transfer-Encoding"), p.Header.Get("Content-Disposition"), p); err != nil {
					return err
				}
			}
		}
		data, err := io.ReadAll(io.LimitReader(decode(enc, body), maxAttachment+1))
		if err != nil || len(data) > maxAttachment {
			return nil
		}
		name := ""
		if _, dp, err := mime.ParseMediaType(disp); err == nil {
			name = dp["filename"]
		}
		if name == "" {
			name = params["name"]
		}
		if n, err := decoder.DecodeHeader(name); err == nil {
			name = n
		}
		attached := strings.HasPrefix(strings.ToLower(disp), "attachment") || name != ""
		switch {
		case mt == "message/rfc822":
			// A forwarded message as an attachment: read it as part of this one.
			if inner, err := Parse(data); err == nil {
				plain = append(plain, "---------- Forwarded message ----------\nFrom: "+inner.FromName+" <"+inner.From+">\nSubject: "+inner.Subject+"\nDate: "+inner.Date+"\n\n"+inner.Text)
				out.Attachments = append(out.Attachments, inner.Attachments...)
			}
		case !attached && mt == "text/plain":
			plain = append(plain, string(data))
		case !attached && mt == "text/html":
			html = append(html, string(data))
		case len(data) > 0:
			if name == "" {
				name = "attachment"
			}
			out.Attachments = append(out.Attachments, Attachment{Name: name, Type: mt, Data: data})
		}
		return nil
	}
	if err := walk(h.Get("Content-Type"), h.Get("Content-Transfer-Encoding"), "", m.Body); err != nil {
		return nil, err
	}
	text := strings.Join(plain, "\n\n")
	if strings.TrimSpace(text) == "" {
		text = HTMLText(strings.Join(html, "\n"))
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if len(text) > maxText {
		text = text[:maxText] + "\n[…the rest of the email is longer than a channel message keeps]"
	}
	out.Text = text
	return out, nil
}

var receivedFor = regexp.MustCompile(`(?i)\bfor\s+<?([^\s<>;]+@[^\s<>;]+)>?`)

func decode(enc string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &stripSpace{r: r})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// stripSpace drops the line breaks base64 bodies are wrapped with.
type stripSpace struct{ r io.Reader }

func (s *stripSpace) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	j := 0
	for i := 0; i < n; i++ {
		if c := p[i]; c != '\r' && c != '\n' && c != ' ' && c != '\t' {
			p[j] = c
			j++
		}
	}
	if j == 0 && err == nil && n > 0 {
		return s.Read(p)
	}
	return j, err
}

var (
	tagBlock = regexp.MustCompile(`(?is)<(script|style|head)[^>]*>.*?</(script|style|head)>`)
	tagBreak = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/tr|/li|/h[1-6])\s*/?>`)
	tagAny   = regexp.MustCompile(`<[^>]+>`)
	blanks   = regexp.MustCompile(`\n{3,}`)
)

// HTMLText is the readable text of an HTML body.
func HTMLText(s string) string {
	s = tagBlock.ReplaceAllString(s, "")
	s = tagBreak.ReplaceAllString(s, "\n")
	s = tagAny.ReplaceAllString(s, "")
	r := strings.NewReplacer("&nbsp;", " ", "&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&rsquo;", "’", "&lsquo;", "‘", "&ldquo;", "“", "&rdquo;", "”")
	s = r.Replace(s)
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		lines = append(lines, strings.TrimSpace(l))
	}
	return strings.TrimSpace(blanks.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// Token is the part of an address before the @, when the address is at the
// given domain; "" otherwise.
func Token(addr, domain string) string {
	addr = strings.ToLower(strings.TrimSpace(addr))
	at := strings.LastIndex(addr, "@")
	if at < 0 || !strings.EqualFold(addr[at+1:], domain) {
		return ""
	}
	local := addr[:at]
	if i := strings.IndexByte(local, '+'); i >= 0 {
		local = local[:i]
	}
	return local
}
