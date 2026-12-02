package vision

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIMDSCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			w.Write([]byte("tok"))
		case r.Header.Get("X-aws-ec2-metadata-token") != "tok":
			w.WriteHeader(401)
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/":
			w.Write([]byte("shared-box\n"))
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/shared-box":
			w.Write([]byte(`{"AccessKeyId":"AK","SecretAccessKey":"SK","Token":"ST","Expiration":"2099-01-01T00:00:00Z"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	old := IMDSBase
	IMDSBase = srv.URL
	defer func() { IMDSBase = old }()
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "")
	c, err := (&CredentialSource{}).Get(context.Background())
	if err != nil || c.AccessKeyID != "AK" || c.SessionToken != "ST" {
		t.Fatalf("%+v %v", c, err)
	}
}
