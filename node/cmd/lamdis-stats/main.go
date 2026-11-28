// lamdis-stats prints the hosted app's aggregate counts (see docs/funnel.md).
//
//	sh ops/stats.sh            # last 30 days
//	sh ops/stats.sh -days 7
//	sh ops/stats.sh -json
//
// It signs the request with the owner's key, ~/.lamdis/ops-stats.key (a
// base64 ed25519 seed), whose public half is compiled into the server.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

type row struct {
	Day    string `json:"day"`
	Step   string `json:"step"`
	Source string `json:"source"`
	N      int    `json:"n"`
}

var steps = []string{"visit", "case_start", "read_done", "letter_done", "doctor_link", "doctor_upload", "appeal_sent"}

func main() {
	base := flag.String("base", "https://app.lamdis.ai", "host")
	days := flag.Int("days", 30, "days back")
	asJSON := flag.Bool("json", false, "print the raw rows")
	keyPath := flag.String("key", filepath.Join(os.Getenv("HOME"), ".lamdis", "ops-stats.key"), "signing key")
	flag.Parse()

	raw, err := os.ReadFile(*keyPath)
	die(err)
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	die(err)
	key := ed25519.NewKeyFromSeed(seed)
	ts := time.Now().Unix()
	sig := ed25519.Sign(key, []byte(fmt.Sprintf("lamdis-ops-stats\n%d", ts)))

	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/ops/stats?days=%d", strings.TrimRight(*base, "/"), *days), nil)
	req.Header.Set("X-Lamdis-Ops", fmt.Sprintf("%d.%s", ts, base64.StdEncoding.EncodeToString(sig)))
	resp, err := http.DefaultClient.Do(req)
	die(err)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		die(fmt.Errorf("%s: %d (wrong key, clock off, or server older than the stats endpoint)", req.URL, resp.StatusCode))
	}
	if *asJSON {
		os.Stdout.Write(body)
		return
	}
	var out struct {
		Since string `json:"since"`
		Rows  []row  `json:"rows"`
	}
	die(json.Unmarshal(body, &out))

	byDay := map[string]map[string]int{}
	bySrc := map[string]map[string]int{}
	for _, r := range out.Rows {
		for _, m := range []struct {
			k string
			t map[string]map[string]int
		}{{r.Day, byDay}, {r.Source, bySrc}} {
			if m.t[m.k] == nil {
				m.t[m.k] = map[string]int{}
			}
			m.t[m.k][r.Step] += r.N
		}
	}
	print := func(title string, t map[string]map[string]int) {
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
		fmt.Fprintf(w, "%s\t%s\t\n", title, strings.Join(steps, "\t"))
		for _, k := range keys {
			fmt.Fprintf(w, "%s", k)
			for _, s := range steps {
				fmt.Fprintf(w, "\t%d", t[k][s])
			}
			fmt.Fprint(w, "\t\n")
		}
		w.Flush()
		fmt.Println()
	}
	fmt.Printf("Lamdis app since %s (UTC days)\n\n", out.Since)
	print("day", byDay)
	print("source", bySrc)
}

func die(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "lamdis-stats:", err)
		os.Exit(1)
	}
}
