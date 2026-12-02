package api

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/inbound"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/vision"
)

// The host's half of email in. SES writes each message it receives for the
// inbound domain to S3 under a prefix; the host reads that prefix, delivers
// each message to the account its address belongs to, and deletes it. S3 is
// the queue: a message the host could not deliver because it was down is
// still there when it comes back.

// InboundConfig turns email in on. All three are needed.
type InboundConfig struct {
	Domain string // in.lamdis.ai
	Bucket string
	Region string
	Prefix string // "incoming/" when empty
}

// InboundFromEnv reads LAMDIS_INBOUND_DOMAIN, LAMDIS_INBOUND_BUCKET and the
// region, or returns nil.
func InboundFromEnv() *InboundConfig {
	c := &InboundConfig{Domain: strings.TrimSpace(os.Getenv("LAMDIS_INBOUND_DOMAIN")),
		Bucket: strings.TrimSpace(os.Getenv("LAMDIS_INBOUND_BUCKET")),
		Region: strings.TrimSpace(os.Getenv("AWS_REGION")), Prefix: strings.TrimSpace(os.Getenv("LAMDIS_INBOUND_PREFIX"))}
	if c.Region == "" {
		c.Region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	if c.Domain == "" || c.Bucket == "" || c.Region == "" {
		return nil
	}
	if c.Prefix == "" {
		c.Prefix = "incoming/"
	}
	return c
}

var inboundIndexMu sync.Mutex

func (h *Host) inboundIndexFile() string { return filepath.Join(h.Root, "inbound-index.json") }

func (h *Host) inboundIndex() map[string]string {
	m := map[string]string{}
	if raw, err := os.ReadFile(h.inboundIndexFile()); err == nil {
		json.Unmarshal(raw, &m)
	}
	return m
}

// indexInbound records which account an address token belongs to.
func (h *Host) indexInbound(token, account string) error {
	inboundIndexMu.Lock()
	defer inboundIndexMu.Unlock()
	m := h.inboundIndex()
	if have, ok := m[token]; ok && have != account {
		return fmt.Errorf("address collision; try again")
	}
	m[token] = account
	raw, _ := json.Marshal(m)
	tmp := h.inboundIndexFile() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, h.inboundIndexFile())
}

// wireInbound gives one account's app its share of email in.
func (h *Host) wireInbound(id, dir string, app *App) {
	app.OwnerEmail = ownerEmail(dir)
	if h.Inbound == nil {
		return
	}
	app.InboundDomain = h.Inbound.Domain
	app.InboundRegister = func(tok string) error { return h.indexInbound(tok, id) }
}

// ownerEmail is the address the account confirmed, or "".
func ownerEmail(dir string) func() string {
	return func() string {
		for _, f := range []string{"email_confirmed", "email"} {
			if raw, err := os.ReadFile(filepath.Join(dir, f)); err == nil && strings.Contains(string(raw), "@") {
				return strings.TrimSpace(string(raw))
			}
		}
		return ""
	}
}

// PollInbound delivers what SES has written, every 20 seconds, until ctx ends.
func (h *Host) PollInbound(ctx context.Context) {
	if h.Inbound == nil {
		return
	}
	s3 := &s3Client{bucket: h.Inbound.Bucket, region: h.Inbound.Region, creds: &vision.CredentialSource{},
		http: &http.Client{Timeout: 30 * time.Second}}
	h.logf("host: email in on for @%s from s3://%s/%s", h.Inbound.Domain, h.Inbound.Bucket, h.Inbound.Prefix)
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		if err := h.drainInbound(ctx, s3); err != nil {
			h.logf("host: email in: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type objectStore interface {
	List(ctx context.Context, prefix string) ([]string, error)
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
}

func (h *Host) drainInbound(ctx context.Context, s3 objectStore) error {
	keys, err := s3.List(ctx, h.Inbound.Prefix)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if strings.HasSuffix(k, "AMAZON_SES_SETUP_NOTIFICATION") {
			s3.Delete(ctx, k)
			continue
		}
		raw, err := s3.Get(ctx, k)
		if err != nil {
			h.logf("host: email in: get %s: %v", k, err)
			continue
		}
		h.logf("host: email in: %s: %s", k, h.deliverRaw(ctx, raw))
		if err := s3.Delete(ctx, k); err != nil {
			h.logf("host: email in: delete %s: %v", k, err)
		}
	}
	return nil
}

// deliverRaw hands one raw message to every account it is addressed to.
func (h *Host) deliverRaw(ctx context.Context, raw []byte) string {
	m, err := inbound.Parse(raw)
	if err != nil {
		return err.Error()
	}
	idx := h.inboundIndex()
	var out []string
	done := map[string]bool{}
	for _, rcpt := range m.Recipients {
		tok := inbound.Token(rcpt, h.Inbound.Domain)
		if tok == "" || done[tok] {
			continue
		}
		done[tok] = true
		acct := idx[tok]
		if acct == "" {
			out = append(out, tok+": no such address")
			continue
		}
		a, err := h.load(acct, "")
		if err != nil {
			out = append(out, tok+": "+err.Error())
			continue
		}
		res, err := a.App.Deliver(ctx, tok, m)
		if err != nil {
			res = err.Error()
		}
		out = append(out, tok+": "+res)
	}
	if len(out) == 0 {
		return "addressed to nobody here"
	}
	return strings.Join(out, "; ")
}

// s3Client is the three S3 calls email in needs, signed by hand like the
// rest of this binary's AWS calls.
type s3Client struct {
	bucket, region string
	creds          *vision.CredentialSource
	http           *http.Client
}

func (c *s3Client) do(ctx context.Context, method, key string, q url.Values) ([]byte, error) {
	cr, err := c.creds.Get(ctx)
	if err != nil {
		return nil, err
	}
	u := &url.URL{Scheme: "https", Host: c.bucket + ".s3." + c.region + ".amazonaws.com", Path: "/" + key}
	if q != nil {
		u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	vision.SignV4(req, nil, cr, c.region, "s3", time.Now())
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 40<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("s3 %s %s: %d %s", method, key, resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 300)])))
	}
	return body, nil
}

func (c *s3Client) List(ctx context.Context, prefix string) ([]string, error) {
	body, err := c.do(ctx, http.MethodGet, "", url.Values{"list-type": {"2"}, "prefix": {prefix}, "max-keys": {"50"}})
	if err != nil {
		return nil, err
	}
	var res struct {
		Contents []struct {
			Key string `xml:"Key"`
		} `xml:"Contents"`
	}
	if err := xml.Unmarshal(body, &res); err != nil {
		return nil, err
	}
	var out []string
	for _, c := range res.Contents {
		if !strings.HasSuffix(c.Key, "/") {
			out = append(out, c.Key)
		}
	}
	return out, nil
}

func (c *s3Client) Get(ctx context.Context, key string) ([]byte, error) {
	return c.do(ctx, http.MethodGet, key, nil)
}

func (c *s3Client) Delete(ctx context.Context, key string) error {
	_, err := c.do(ctx, http.MethodDelete, key, nil)
	return err
}
