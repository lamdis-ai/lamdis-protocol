package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/packs"
)

type fillModel struct{}

func (fillModel) Complete(ctx context.Context, msgs []agent.Message, tools []agent.ToolSpec) (agent.Message, agent.Usage, error) {
	args, _ := json.Marshal(map[string]any{"values": []any{
		map[string]any{"id": "f1", "value": "Rosa's Taqueria LLC", "from": "business_name"},
		map[string]any{"id": "f2", "value": "01/15/2027", "from": "effective_date"},
		map[string]any{"id": "f3", "value": "Restaurant", "from": "operations"},   // an option grounded in the record
		map[string]any{"id": "f4", "value": "99-1111111", "from": "fein"},         // not on the record: dropped
		map[string]any{"id": "f5", "value": "$2,000,000", "from": "revenue"},      // contradicts the record: dropped
		map[string]any{"id": "f6", "value": "Bakery", "from": "operations"},       // not an option the record supports
		map[string]any{"id": "nope", "value": "x", "from": "business_name"},       // no such box
	}})
	tc := agent.ToolCall{ID: "1", Type: "function"}
	tc.Function.Name, tc.Function.Arguments = "submit_fill", string(args)
	return agent.Message{Role: "assistant", ToolCalls: []agent.ToolCall{tc}}, agent.Usage{}, nil
}

func TestExtensionFill(t *testing.T) {
	h := &Host{Root: t.TempDir(), NewCaseModel: func(int) agent.Model { return fillModel{} }, Now: func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) }}
	h.accounts = map[string]*Account{}
	h.ctx = context.Background()
	acct, err := h.load("agency2", "")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := packs.Get("insurance")
	res, _ := acct.App.installPack(context.Background(), p, "")
	st := desk.For(acct.Dir)
	d, _ := st.Desk(res.Channels["New business"])
	rec, _ := st.New(d, h.now())
	st.Update(rec.ID, h.now(), func(r *desk.Record) error {
		r.Set("business_name", desk.Fact{Value: "Rosa's Taqueria LLC"})
		r.Set("effective_date", desk.Fact{Value: "2027-01-15"})
		r.Set("operations", desk.Fact{Value: "Full-service restaurant, 60 seats"})
		r.Set("revenue", desk.Fact{Value: "1250000.00"})
		return nil
	})
	call := func(path, auth, body string) (int, map[string]any) {
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		acct.mux.ServeHTTP(w, r)
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}
	_, k := call("/app/api/extension/key", "", `{"label":"Chrome at work"}`)
	key, _ := k["key"].(string)
	if id, ok := h.readExtensionKey(key); !ok || id != "agency2" {
		t.Fatalf("the key does not open its account: %q", key)
	}
	if _, ok := h.readExtensionKey(key[:len(key)-2] + "00"); ok {
		t.Fatal("a wrong key was accepted")
	}
	_, recs := call("/app/api/fill/records", "", "")
	list := recs["records"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["ref"] != "rec:"+rec.ID {
		t.Fatalf("records: %+v", list)
	}
	form := `{"ref":"rec:` + rec.ID + `","page":"carrier portal","fields":[
		{"id":"f1","label":"Named insured"},{"id":"f2","label":"Effective date","placeholder":"MM/DD/YYYY"},
		{"id":"f3","label":"Class","options":["Restaurant","Retail","Office"]},{"id":"f4","label":"FEIN"},
		{"id":"f5","label":"Annual sales"},{"id":"f6","label":"Other class","options":["Bakery","Bar"]}]}`
	code, v := call("/app/api/fill", "", form)
	if code != 200 {
		t.Fatalf("%d %+v", code, v)
	}
	got := map[string]string{}
	for _, x := range v["values"].([]any) {
		m := x.(map[string]any)
		got[m["id"].(string)] = m["value"].(string)
	}
	want := map[string]string{"f1": "Rosa's Taqueria LLC", "f2": "01/15/2027", "f3": "Restaurant"}
	if len(got) != len(want) {
		t.Fatalf("filled %v, want only %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Fatalf("%s = %q, want %q", k, got[k], w)
		}
	}
}
