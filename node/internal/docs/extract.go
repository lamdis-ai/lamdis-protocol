// Package docs turns documents into text without a vision model when it can.
//
// Most business paperwork arrives as PDFs made by software (applications,
// invoices, dec pages, bills of lading), and those carry their text: reading
// it directly is free, exact and instant. Photos go to Amazon Textract, which
// reads printed text for a fraction of a cent a page. Only what neither can
// handle (a scanned PDF of several pages, a handwritten form) is left for the
// caller's vision model.
package docs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/vision"
	"github.com/ledongthuc/pdf"
)

// PDFText reads a PDF's text layer, page by page, with "--- page N ---"
// markers. ok is false when the PDF has too little text to be anything but
// a scan.
func PDFText(data []byte) (text string, pages int, ok bool) {
	defer func() {
		if recover() != nil {
			text, pages, ok = "", 0, false
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", 0, false
	}
	pages = r.NumPage()
	var b strings.Builder
	chars := 0
	for i := 1; i <= pages; i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		rows, err := p.GetTextByRow()
		fmt.Fprintf(&b, "--- page %d ---\n", i)
		if err != nil {
			continue
		}
		// Read top-down: a larger Y is higher on the page.
		sort.SliceStable(rows, func(a, c int) bool { return rows[a].Position < rows[c].Position })
		for _, row := range rows {
			ws := row.Content
			sort.SliceStable(ws, func(a, c int) bool { return ws[a].X < ws[c].X })
			var lb strings.Builder
			prevEnd, prevSize := -1.0, 0.0
			for _, w := range ws {
				if w.S == "" {
					continue
				}
				if prevEnd >= 0 {
					gap := w.X - prevEnd
					size := w.FontSize
					if size <= 0 {
						size = prevSize
					}
					if gap > 0.18*size && !strings.HasSuffix(lb.String(), " ") && !strings.HasPrefix(w.S, " ") {
						if gap > 2.5*size {
							lb.WriteString("  ")
						} else {
							lb.WriteString(" ")
						}
					}
				}
				lb.WriteString(w.S)
				prevEnd, prevSize = w.X+w.W, w.FontSize
			}
			s := strings.TrimSpace(lb.String())
			if s != "" {
				b.WriteString(s + "\n")
				chars += len(s)
			}
		}
	}
	if pages == 0 || chars < 40*pages {
		return b.String(), pages, false
	}
	return b.String(), pages, true
}

// Textract reads printed text from an image (or a one-page PDF).
type Textract struct {
	Region string
	Creds  *vision.CredentialSource
	HTTP   *http.Client
}

// NewTextract returns a Textract reader for a region.
func NewTextract(region string) *Textract {
	if region == "" {
		region = "us-east-1"
	}
	return &Textract{Region: region, Creds: &vision.CredentialSource{}, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// Read returns the document's lines, top to bottom.
func (t *Textract) Read(ctx context.Context, data []byte) (string, error) {
	if len(data) > 10<<20 {
		return "", fmt.Errorf("textract: file over 10 MB")
	}
	payload, _ := json.Marshal(map[string]any{"Document": map[string]any{"Bytes": base64.StdEncoding.EncodeToString(data)}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://textract."+t.Region+".amazonaws.com/", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "Textract.DetectDocumentText")
	cr, err := t.Creds.Get(ctx)
	if err != nil {
		return "", err
	}
	vision.SignV4(req, payload, cr, t.Region, "textract", time.Now())
	resp, err := t.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("textract: %d %s", resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 200)])))
	}
	var out struct {
		Blocks []struct {
			BlockType string `json:"BlockType"`
			Text      string `json:"Text"`
			Page      int    `json:"Page"`
			Geometry  struct {
				BoundingBox struct {
					Top  float64 `json:"Top"`
					Left float64 `json:"Left"`
				} `json:"BoundingBox"`
			} `json:"Geometry"`
		} `json:"Blocks"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	var b strings.Builder
	n := 0
	for _, bl := range out.Blocks {
		if bl.BlockType == "LINE" && strings.TrimSpace(bl.Text) != "" {
			b.WriteString(bl.Text + "\n")
			n++
		}
	}
	if n == 0 {
		return "", fmt.Errorf("textract: no text found")
	}
	return b.String(), nil
}
