package inbound

import (
	"encoding/base64"
	"strings"
	"testing"
)

func forward(pdf []byte) string {
	b := base64.StdEncoding.EncodeToString(pdf)
	return "Received: from mail-qk1-f170.google.com by inbound-smtp.us-east-1.amazonaws.com with SMTP id abc for k7hq2mx9pw@in.lamdis.ai;\r\n" +
		"X-SES-Spam-Verdict: PASS\r\nX-SES-Virus-Verdict: PASS\r\n" +
		"From: Dana Ruiz <dana@acmefreight.com>\r\nTo: claims@acmefreight.com\r\n" +
		"Subject: =?UTF-8?Q?Fwd:_Damaged_pallets_=E2=80=93_PRO_448812?=\r\nDate: Tue, 1 Dec 2026 09:14:00 -0500\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n" +
		"--b1\r\nContent-Type: multipart/alternative; boundary=\"b2\"\r\n\r\n" +
		"--b2\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
		"Two pallets arrived crushed. POD attached with exceptions noted.=0D=0A=0D=0A---------- Forwarded message ---------\r\n" +
		"--b2\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n<p>Two pallets arrived crushed.</p>\r\n--b2--\r\n" +
		"--b1\r\nContent-Type: application/pdf; name=\"POD 448812.pdf\"\r\nContent-Disposition: attachment; filename=\"POD 448812.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		b[:len(b)/2] + "\r\n" + b[len(b)/2:] + "\r\n--b1--\r\n"
}

func TestForwardedClaim(t *testing.T) {
	pdf := []byte("%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF")
	m, err := Parse([]byte(forward(pdf)))
	if err != nil {
		t.Fatal(err)
	}
	if m.From != "dana@acmefreight.com" || m.FromName != "Dana Ruiz" {
		t.Fatalf("from: %q %q", m.From, m.FromName)
	}
	if m.Subject != "Fwd: Damaged pallets – PRO 448812" {
		t.Fatalf("subject: %q", m.Subject)
	}
	if !strings.Contains(m.Text, "Two pallets arrived crushed") || strings.Contains(m.Text, "<p>") {
		t.Fatalf("text: %q", m.Text)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "POD 448812.pdf" || string(m.Attachments[0].Data) != string(pdf) {
		t.Fatalf("attachments: %+v", m.Attachments)
	}
	found := false
	for _, r := range m.Recipients {
		if Token(r, "in.lamdis.ai") == "k7hq2mx9pw" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the envelope recipient was lost: %v", m.Recipients)
	}
	if !m.Clean {
		t.Fatal("a clean message was marked unclean")
	}
}

func TestVirusVerdict(t *testing.T) {
	raw := "X-SES-Virus-Verdict: FAIL\r\nFrom: a@b.com\r\nTo: x@in.lamdis.ai\r\nSubject: hi\r\n\r\nhello"
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if m.Clean {
		t.Fatal("virus verdict ignored")
	}
}

func TestHTMLOnly(t *testing.T) {
	raw := "From: a@b.com\r\nTo: x@in.lamdis.ai\r\nSubject: hi\r\nContent-Type: text/html\r\n\r\n<html><head><style>p{}</style></head><body><p>Loss run&nbsp;attached</p><div>Thanks</div></body></html>"
	m, _ := Parse([]byte(raw))
	if m.Text != "Loss run attached\nThanks" {
		t.Fatalf("%q", m.Text)
	}
}

func TestToken(t *testing.T) {
	if Token("K7HQ2MX9PW+claims@IN.lamdis.ai", "in.lamdis.ai") != "k7hq2mx9pw" {
		t.Fatal("plus address or case not handled")
	}
	if Token("k7hq2mx9pw@lamdis.ai", "in.lamdis.ai") != "" {
		t.Fatal("wrong domain accepted")
	}
}
