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

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coderabbit-demo/gev/engine"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"
	"github.com/open-policy-agent/opa/v1/rego"
	sdnats "gitlab.com/sencillodev/sencillo-go/transports/nats"
	"go.opentelemetry.io/otel"
)

type fakeProvider struct{ calls atomic.Int32 }

func (p *fakeProvider) Evaluate(_ context.Context, state any, questions map[string]engine.Question) (engine.Response, error) {
	p.calls.Add(1)
	if state == "null answer" {
		return engine.ValidateResponse([]byte(`{"answers":{"q":{"noul":null}}}`), questions)
	}
	if state != "hello" || questions["q"].Instructions != "greeting?" {
		return engine.Response{}, errors.New("private provider detail")
	}
	model := "test"
	return engine.Response{Model: &model, Answers: map[string]map[string]any{"q": {"noul": 0.8}}}, nil
}

func TestDecisions(t *testing.T) {
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	defer s.Shutdown()
	if !s.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS did not start")
	}
	nc, err := nats.Connect(s.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	svc, err := micro.AddService(nc, micro.Config{Name: "workers", Version: "1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Stop()
	provider := &fakeProvider{}
	d := Decisions{Provider: provider, MaxBytes: 128}
	app := sdnats.AppContext{Logger: slog.New(slog.DiscardHandler), Conn: nc, Tracer: otel.Tracer("test"), Propagator: otel.GetTextMapPropagator()}
	if err := d.Register(t.Context(), svc, "test", app); err != nil {
		t.Fatal(err)
	}
	endpoints := svc.Info().Endpoints
	const subject = "test.decisions.POST.evaluate"
	if len(endpoints) != 1 || endpoints[0].Subject != subject || endpoints[0].QueueGroup != "workers" {
		t.Fatalf("unexpected endpoints: %+v", endpoints)
	}
	const valid = `{"state":"hello","questions":{"q":{"type":"noul","instructions":"greeting?"}}}`
	t.Run("malformed bridge query", func(t *testing.T) {
		inbox := nats.NewInbox()
		sub, err := nc.SubscribeSync(inbox)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()
		msg := nats.NewMsg(subject)
		msg.Header.Set("X-Request-ID", "bridge")
		msg.Header.Set("X-NatsBridge-UrlQuery", "bad=%zz")
		msg.Reply = inbox
		msg.Data = []byte(valid)
		if err := nc.PublishMsg(msg); err != nil {
			t.Fatal(err)
		}
		resp, err := sub.NextMsg(time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Header.Get(micro.ErrorCodeHeader) != "400" {
			t.Fatalf("expected 400: %s", resp.Data)
		}
		if _, err := sub.NextMsg(150 * time.Millisecond); !errors.Is(err, nats.ErrTimeout) {
			t.Fatalf("expected only one reply, got %v", err)
		}
		if provider.calls.Load() != 0 {
			t.Fatal("malformed query reached provider")
		}
	})
	t.Run("published schemas", func(t *testing.T) {
		testSchemas(t, endpoints[0].Metadata)
	})
	tt := []struct{ name, body, id, code string }{
		{"success", valid, "1", ""},
		{"missing header", valid, "", "400"},
		{"malformed", "{", "2", "400"},
		{"unknown field", strings.Replace(valid, `"state"`, `"private":0,"state"`, 1), "15", "400"},
		{"unknown question field", strings.Replace(valid, `"type"`, `"private":true,"type"`, 1), "16", "400"},
		{"wrong case", strings.Replace(valid, `"state"`, `"State"`, 1), "17", "400"},
		{"duplicate question", strings.Replace(valid, `"q":`, `"\u0071":{},"q":`, 1), "18", "400"},
		{"duplicate option", `{"state":"hello","questions":{"q":{"type":"choice","instructions":"test","criteria":{"a":"A","b":"B","a":"C"}}}}`, "19", "400"},
		{"wrong state type", strings.Replace(valid, `"hello"`, `42`, 1), "20", "400"},
		{"blank name", strings.Replace(valid, `"q"`, `" "`, 1), "21", "400"},
		{"blank instructions", strings.Replace(valid, "greeting?", " ", 1), "22", "400"},
		{"nul state", strings.Replace(valid, "hello", `x\u0000`, 1), "23", "400"},
		{"missing questions", `{"state":"hello"}`, "3", "400"},
		{"empty state", strings.Replace(valid, "hello", "", 1), "4", "400"},
		{"unknown type", strings.Replace(valid, "noul", "bad", 1), "5", "400"},
		{"noul criteria", `{"state":"hello","questions":{"q":{"type":"noul","instructions":"test","criteria":[]}}}`, "9", "400"},
		{"missing options", strings.Replace(valid, "noul", "choice", 1), "10", "400"},
		{"one option", `{"state":"hello","questions":{"q":{"type":"choice","instructions":"test","criteria":{"a":"A"}}}}`, "11", "400"},
		{"invalid description", `{"state":"hello","questions":{"q":{"type":"choice","instructions":"test","criteria":{"a":"A","b":1}}}}`, "12", "400"},
		{"unordered levels", `{"state":"hello","questions":{"q":{"type":"score","instructions":"test","criteria":{"a":"A","b":"B"}}}}`, "13", "400"},
		{"blank level", `{"state":"hello","questions":{"q":{"type":"score","instructions":"test","criteria":["low"," "]}}}`, "14", "400"},
		{"extra JSON", valid + "{}", "6", "400"},
		{"oversize", valid + strings.Repeat(" ", 128), "7", "400"},
		{"upstream", strings.Replace(valid, "hello", "fail", 1), "8", "502"},
		{"null provider answer", strings.Replace(valid, "hello", "null answer", 1), "24", "502"},
	}
	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			msg := nats.NewMsg(subject)
			before := provider.calls.Load()
			msg.Data = []byte(v.body)
			if v.id != "" {
				msg.Header.Set("X-Request-ID", v.id)
			}
			resp, err := nc.RequestMsg(msg, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if code := resp.Header.Get("Nats-Service-Error-Code"); code != v.code {
				t.Fatalf("expected %q got %q: %s", v.code, code, resp.Data)
			}
			if v.name == "unknown type" && !strings.Contains(string(resp.Data), "question type must be noul") {
				t.Fatalf("expected type guidance: %s", resp.Data)
			}
			if v.name == "one option" && string(resp.Data) != `{"errors": ["questions[1]: choice criteria must contain 2 to 255 named options"]}` {
				t.Fatalf("unexpected validation error: %s", resp.Data)
			}
			if strings.Contains(string(resp.Data), "private") {
				t.Fatal("provider error leaked")
			}
			if v.code == "400" && provider.calls.Load() != before {
				t.Fatal("invalid request reached provider")
			}
			if v.code == "" && string(resp.Data) != `{"answers":{"q":{"noul":0.8}},"model":"test","usage":{"input_tokens":null,"output_tokens":null}}` {
				t.Fatalf("unexpected reply %s", resp.Data)
			}
		})
	}
}

func TestQuestionErrorPosition(t *testing.T) {
	for _, invalid := range []string{
		`{"type":"choice","instructions":"private","criteria":{}}`,
		`{"type":"score","instructions":"private","criteria":["low",1]}`,
		`{"type":"private","instructions":"private"}`,
		`{"type":"noul","instructions":" "}`,
		`{"type":"noul","instructions":true}`,
		`{"type":"noul","private":true}`,
	} {
		body := `{"state":"private","questions":{"z":{"type":"noul","instructions":"ok"},"private":` + invalid + `}}`
		var req request
		err := req.decode([]byte(body), len(body))
		if err == nil || !strings.HasPrefix(err.Error(), "questions[2]: ") || strings.Contains(err.Error(), "private") {
			t.Errorf("expected safe error for second question, got %v", err)
		}
	}
}

func testSchemas(t *testing.T, metadata map[string]string) {
	t.Helper()
	query, err := rego.New(rego.Query(`json.match_schema(input.body, input.schema)[0]`)).PrepareForEval(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const requestBody = `{"state":"Hello","questions":{
		"greeting":{"type":"noul","instructions":"Is this a greeting?"},
		"language":{"type":"choice","instructions":"Identify the language.","criteria":{"en":"English","fr":"French"}},
		"tone":{"type":"score","instructions":"Rate the tone.","criteria":["cold","neutral","warm"]}
	}}`
	const responseBody = `{"answers":{
		"greeting":{"noul":0.98},
		"language":{"choice":"en","probabilities":{"en":0.99,"fr":0.01},"confidence":0.99},
		"tone":{"score":1.2,"probabilities":[0.1,0.6,0.3],"confidence":0.6}
	},"model":"jev-latest","usage":{"input_tokens":42,"output_tokens":8}}`
	tt := []struct {
		name, key, old, replacement string
		valid                       bool
	}{
		{"mixed request", "request_schema", "", "", true},
		{"unknown request field", "request_schema", `"state":`, `"extra":0,"state":`, false},
		{"unknown question field", "request_schema", `"type":"noul"`, `"type":"noul","extra":0`, false},
		{"nul state", "request_schema", "Hello", `Hello\u0000`, false},
		{"one choice", "request_schema", `,"fr":"French"`, "", false},
		{"choice array", "request_schema", `{"en":"English","fr":"French"}`, `["en","fr"]`, false},
		{"score object", "request_schema", `["cold","neutral","warm"]`, `{"a":"cold","b":"warm"}`, false},
		{"mixed response", "response_schema", "", "", true},
		{"nullable usage", "response_schema", "42", "null", true},
		{"negative tokens", "response_schema", "42", "-1", false},
		{"fractional tokens", "response_schema", `"output_tokens":8`, `"output_tokens":0.5`, false},
		{"extra usage field", "response_schema", `"input_tokens":42`, `"other":1,"input_tokens":42`, false},
		{"extra answer field", "response_schema", `"noul":0.98`, `"noul":0.98,"other":1`, false},
		{"null probability", "response_schema", "0.98", "null", false},
		{"empty choice probabilities", "response_schema", `{"en":0.99,"fr":0.01}`, `{}`, false},
		{"empty score probabilities", "response_schema", `[0.1,0.6,0.3]`, `[]`, false},
		{"out of range probability", "response_schema", "0.3", "1.3", false},
		{"missing confidence", "response_schema", `,"confidence":0.6`, "", false},
	}
	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			body := requestBody
			if v.key == "response_schema" {
				body = responseBody
			}
			body = strings.Replace(body, v.old, v.replacement, 1)
			if !json.Valid([]byte(body)) {
				t.Fatal("invalid test JSON")
			}
			input := map[string]any{"body": body, "schema": metadata[v.key]}
			result, err := query.Eval(t.Context(), rego.EvalInput(input))
			if err != nil || len(result) != 1 || result[0].Expressions[0].Value != v.valid {
				t.Fatalf("expected schema match %t, got %v, %v", v.valid, result, err)
			}
		})
	}
}

func TestQuestionCount(t *testing.T) {
	questions := make(map[string]engine.Question)
	for i := range 256 {
		questions[fmt.Sprint(i)] = engine.Question{Type: "noul", Instructions: "test"}
		if len(questions) < 255 {
			continue
		}
		data, err := json.Marshal(request{State: "hello", Questions: questions})
		if err != nil {
			t.Fatal(err)
		}
		var req request
		if err := req.decode(data, len(data)); (err == nil) != (len(questions) == 255) {
			t.Fatalf("unexpected result for %d questions: %v", len(questions), err)
		}
	}
}

func TestMixedOutputPolicy(t *testing.T) {
	policy, err := engine.CompileOutputPolicy(t.Context(), `package gev.output
result := input.data.answers.kind.choice if {
    input.command == "nats"
    input.data.answers.q.noul == 0.8
    input.data.answers.kind.probabilities.hi == 0.9
    input.data.answers.rating.score == 0.75
    input.data.answers.rating.probabilities[1] == 0.75
    input.data.answers.rating.confidence == 0.6
    input.data.usage.input_tokens == 12
    input.data.model == "test"
}`)
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"state":"hello","questions":{
		"q":{"type":"noul","instructions":"greeting?"},
		"kind":{"type":"choice","instructions":"classify","criteria":{"hi":"greeting","bye":"farewell"}},
		"rating":{"type":"score","instructions":"rate","criteria":["poor","good"]}
	}}`
	var req request
	if err := req.decode([]byte(body), len(body)); err != nil {
		t.Fatal(err)
	}
	response, err := engine.ValidateResponse([]byte(`{"model":"test","usage":{"input_tokens":12,"output_tokens":3},"answers":{
		"q":{"noul":0.8},
		"kind":{"choice":"hi","confidence":0.9,"probabilities":{"hi":0.9,"bye":0.1}},
		"rating":{"score":0.75,"confidence":0.6,"probabilities":[0.25,0.75]}
	}}`), req.Questions)
	if err != nil {
		t.Fatal(err)
	}
	d := Decisions{Policy: policy}
	got, err := d.output(t.Context(), response)
	if err != nil || got != "hi" {
		t.Fatalf("expected filtered choice, got %v, %v", got, err)
	}
	delete(response.Answers, "rating")
	if got, err := d.output(t.Context(), response); err == nil || got != nil {
		t.Fatal("undefined policy result must fail without a reply body")
	}
}
