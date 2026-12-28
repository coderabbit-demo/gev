// Copyright 2026 CodeRabbit
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateResponse(t *testing.T) {
	questions := map[string]Question{"a": {Type: "noul"}, "b": {Type: "choice", Criteria: map[string]string{"x": "first", "y": "second"}}, "c": {Type: "score", Criteria: []string{"low", "high"}}}
	good := `{"answers":{"a":{"noul":0.8},"b":{"choice":"x","probabilities":{"x":0.8,"y":0.2},"confidence":0.9},"c":{"score":1,"probabilities":[0.1,0.9],"confidence":0.8}},"model":"test","usage":{"input_tokens":3,"output_tokens":2}}`
	result, err := ValidateResponse([]byte(good), questions)
	if err != nil || result.Answers["a"]["noul"] != .8 || *result.Usage.InputTokens != 3 {
		t.Fatalf("unexpected valid response: %+v %v", result, err)
	}
	for _, invalid := range []string{
		`{}`, `{"answers":{"a":{"noul":0.8}}}`, strings.Replace(good, `"noul":0.8`, `"noul":2`, 1),
		strings.Replace(good, `"choice":"x"`, `"choice":"z"`, 1),
		strings.Replace(good, `"confidence":0.9`, `"confidence":true`, 1),
		strings.Replace(good, `"probabilities":[0.1,0.9]`, `"probabilities":[0.1]`, 1),
		strings.Replace(good, `"input_tokens":3`, `"input_tokens":-1`, 1),
	} {
		if _, err := ValidateResponse([]byte(invalid), questions); err == nil {
			t.Errorf("accepted invalid response %s", invalid)
		}
	}
}

func TestValidateResponseNullNumbers(t *testing.T) {
	choice := Question{Type: "choice", Criteria: map[string]string{"x": "first", "y": "second"}}
	score := Question{Type: "score", Criteria: []string{"low", "high"}}
	tt := []struct {
		name     string
		question Question
		answer   string
	}{
		{"noul", Question{Type: "noul"}, `{"noul":null}`},
		{"choice confidence", choice, `{"choice":"x","confidence":null,"probabilities":{"x":1,"y":0}}`},
		{"choice probability", choice, `{"choice":"x","confidence":1,"probabilities":{"x":1,"y":null}}`},
		{"score", score, `{"score":null,"confidence":1,"probabilities":[1,0]}`},
		{"score confidence", score, `{"score":0,"confidence":null,"probabilities":[1,0]}`},
		{"score probability", score, `{"score":0,"confidence":1,"probabilities":[1,null]}`},
		{"indexed score probability", score, `{"score":0,"confidence":1,"probabilities":{"0":1,"1":null}}`},
	}
	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			questions := map[string]Question{"q": v.question}
			body := `{"answers":{"q":` + v.answer + `},"usage":{"input_tokens":null,"output_tokens":null}}`
			if _, err := ValidateResponse([]byte(body), questions); err == nil {
				t.Fatal("accepted null as a number")
			}
			result, err := ValidateResponse([]byte(strings.Replace(body, "null", "0", 1)), questions)
			if err != nil || result.Usage.InputTokens != nil || result.Usage.OutputTokens != nil {
				t.Fatalf("expected valid zero and nullable usage, got %+v, %v", result, err)
			}
		})
	}
}

func TestClientRequestAndRetries(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("missing authorization")
		}
		var payload struct {
			Model     string              `json:"model"`
			State     string              `json:"state"`
			Images    []string            `json:"images"`
			Questions map[string]Question `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Model != "local-jev" || payload.State != "data" || payload.Images != nil || payload.Questions["result"].Type != "noul" {
			t.Errorf("bad payload %+v: %v", payload, err)
		}
		if calls.Load() == 1 {
			w.WriteHeader(429)
			return
		}
		_, _ = w.Write([]byte(`{"answers":{"result":{"noul":0.9}}}`))
	}))
	defer server.Close()
	client := &Client{URL: server.URL, Model: "local-jev", APIKey: "secret", Timeout: time.Second, Retries: 1}
	result, err := client.Evaluate(context.Background(), "data", map[string]Question{"result": {Type: "noul", Instructions: "x"}})
	if err != nil || calls.Load() != 2 || result.Answers["result"]["noul"] != .9 {
		t.Fatalf("result %+v, calls %d, error %v", result, calls.Load(), err)
	}
}

func TestClientImagePayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if string(payload["state"]) != `{}` {
			t.Errorf("image-only request state: %s", payload["state"])
		}
		var images []string
		if err := json.Unmarshal(payload["images"], &images); err != nil || len(images) != 2 || images[0] != "AQI=" || images[1] != "AwQ=" {
			t.Errorf("images=%v err=%v", images, err)
		}
		_, _ = w.Write([]byte(`{"answers":{"q":{"noul":0.9}}}`))
	}))
	defer server.Close()
	client := &Client{URL: server.URL, Model: "test", Timeout: time.Second}
	result, err := client.EvaluateWithImages(context.Background(), map[string]any{}, map[string]Question{"q": {Type: "noul"}}, []string{"AQI=", "AwQ="})
	if err != nil || result.Answers["q"]["noul"] != .9 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestClientUsesSharedTokenForCustomEndpoint(t *testing.T) {
	t.Setenv("GEV_TOKEN", "shared-token")
	t.Setenv("TYPESAFE_API_KEY", "typesafe-only")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer shared-token" {
			t.Errorf("unexpected authorization header: %q", got)
		}
		_, _ = w.Write([]byte(`{"answers":{"q":{"noul":0.9}}}`))
	}))
	defer server.Close()
	client := &Client{URL: server.URL, Model: "test", Timeout: time.Second}
	if _, err := client.Evaluate(context.Background(), "data", map[string]Question{"q": {Type: "noul"}}); err != nil {
		t.Fatal(err)
	}
}

func TestClientDoesNotRetryAuthOrMalformedBody(t *testing.T) {
	for _, response := range []struct {
		status int
		body   string
	}{{401, "secret body"}, {200, "not-json"}} {
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(response.status)
			_, _ = w.Write([]byte(response.body))
		}))
		client := &Client{URL: server.URL, Model: "test", APIKey: "secret", Timeout: time.Second, Retries: 2}
		_, err := client.Evaluate(context.Background(), "x", map[string]Question{"q": {Type: "noul"}})
		server.Close()
		if err == nil || calls != 1 || strings.Contains(err.Error(), "secret") {
			t.Errorf("calls=%d error=%v", calls, err)
		}
	}
}

func TestCredentials(t *testing.T) {
	t.Setenv("GEV_TOKEN", "")
	t.Setenv("GEV_TYPESAFE_API_KEY", "")
	t.Setenv("GEV_TYPESAFE_CREDENTIALS_FILE", "")
	path := filepath.Join(t.TempDir(), "credentials.env")
	if err := os.WriteFile(path, []byte("export TYPESAFE_API_KEY='file-key'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TYPESAFE_CREDENTIALS_FILE", path)
	t.Setenv("TYPESAFE_API_KEY", "")
	key, err := LoadAPIKey()
	if err != nil || key != "file-key" {
		t.Fatalf("key=%q err=%v", key, err)
	}
	t.Setenv("TYPESAFE_API_KEY", "env-key")
	key, err = LoadAPIKey()
	if err != nil || key != "env-key" {
		t.Fatalf("key=%q err=%v", key, err)
	}
	t.Setenv("GEV_TYPESAFE_API_KEY", "gev-key")
	key, err = LoadAPIKey()
	if err != nil || key != "gev-key" {
		t.Fatalf("GEV key=%q err=%v", key, err)
	}
	t.Setenv("GEV_TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("GEV_TYPESAFE_CREDENTIALS_FILE", path)
	t.Setenv("TYPESAFE_CREDENTIALS_FILE", "missing")
	key, err = LoadAPIKey()
	if err != nil || key != "file-key" {
		t.Fatalf("GEV credentials file key=%q err=%v", key, err)
	}
	t.Setenv("GEV_TOKEN", "shared-key")
	key, err = LoadAPIKey()
	if err != nil || key != "shared-key" {
		t.Fatalf("shared token key=%q err=%v", key, err)
	}
}
