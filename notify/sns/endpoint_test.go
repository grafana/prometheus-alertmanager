// Copyright 2021 Prometheus Team
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sns

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/go-kit/log"
	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/sigv4"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/notify/test"
	"github.com/prometheus/alertmanager/types"
)

// requestRecorder records the host and form Action of each request and
// refuses all of them, so no request leaves the process.
type requestRecorder struct {
	mu      sync.Mutex
	actions map[string][]string // host -> actions
}

func (r *requestRecorder) record(req *http.Request) {
	action := ""
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err == nil {
			if values, err := url.ParseQuery(string(body)); err == nil {
				action = values.Get("Action")
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.actions[req.URL.Host] = append(r.actions[req.URL.Host], action)
}

func (r *requestRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.record(req)
	return nil, errors.New("request refused by test transport")
}

func (r *requestRecorder) get(host string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.actions[host]...)
}

func (r *requestRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, a := range r.actions {
		out = append(out, a...)
	}
	return out
}

// TestAPIURLNotUsedForCredentials checks that the configured API URL is only
// used by the SNS client, and not by credential providers built from the AWS
// session (here: web identity, which calls STS).
func TestAPIURLNotUsedForCredentials(t *testing.T) {
	// The SNS endpoint. It replies 200 with a body that is not a valid STS
	// response.
	apiRecorder := &requestRecorder{actions: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiRecorder.record(r)
		_, _ = w.Write([]byte("not an AWS response"))
	}))
	defer srv.Close()
	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)

	// Requests made by the SDK's default HTTP client (used by the session and
	// so by the STS client of the web identity provider) are recorded and
	// refused.
	defaultRecorder := &requestRecorder{actions: map[string][]string{}}
	origTransport := http.DefaultClient.Transport
	http.DefaultClient.Transport = defaultRecorder
	t.Cleanup(func() { http.DefaultClient.Transport = origTransport })

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("test-token"), 0o600))
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID":           "",
		"AWS_SECRET_ACCESS_KEY":       "",
		"AWS_SESSION_TOKEN":           "",
		"AWS_PROFILE":                 "",
		"AWS_SDK_LOAD_CONFIG":         "",
		"AWS_CONFIG_FILE":             filepath.Join(dir, "config"),
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "credentials"),
		"AWS_EC2_METADATA_DISABLED":   "true",
		"AWS_WEB_IDENTITY_TOKEN_FILE": tokenFile,
		"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/test",
		"AWS_ROLE_SESSION_NAME":       "test",
	} {
		t.Setenv(k, v)
	}

	n, err := New(&config.SNSConfig{
		HTTPConfig: &commoncfg.HTTPClientConfig{},
		APIUrl:     srv.URL,
		Sigv4:      sigv4.SigV4Config{Region: "us-east-1"},
		TopicARN:   "arn:aws:sns:us-east-1:123456789012:test",
		Message:    "test",
	}, test.CreateTmpl(t), log.NewNopLogger())
	require.NoError(t, err)

	_, err = n.Notify(context.Background(), &types.Alert{
		Alert: model.Alert{Labels: model.LabelSet{"alertname": "test"}},
	})
	// Credentials cannot be retrieved, since the STS request is refused.
	require.Error(t, err)

	// The credential exchange was attempted, but not against the API URL.
	require.Contains(t, defaultRecorder.all(), "AssumeRoleWithWebIdentity")
	require.Empty(t, defaultRecorder.get(srvURL.Host))
	require.NotContains(t, apiRecorder.all(), "AssumeRoleWithWebIdentity")
}
