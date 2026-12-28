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
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/coderabbit-demo/gev/engine"
	"github.com/nats-io/nats.go/micro"
	sderrors "gitlab.com/sencillodev/sencillo-go/errors"
	sdnats "gitlab.com/sencillodev/sencillo-go/transports/nats"
)

type Decisions struct {
	Provider engine.Provider
	MaxBytes int
	Policy   *engine.OutputPolicy
}

type request struct {
	State     string                     `json:"state"`
	Questions map[string]engine.Question `json:"questions"`
}

const requestSchema = `{
 "type":"object","required":["state","questions"],"additionalProperties":false,
 "properties":{
  "state":{"type":"string","pattern":"\\S","not":{"pattern":"\u0000"}},
  "questions":{"type":"object","minProperties":1,"maxProperties":255,
   "propertyNames":{"pattern":"\\S"},
   "additionalProperties":{"type":"object","required":["type","instructions"],"additionalProperties":false,
    "properties":{"type":{"type":"string"},"instructions":{"type":"string","pattern":"\\S"},"criteria":{}},
    "oneOf":[
     {"properties":{"type":{"const":"noul"},"criteria":{"type":"null"}}},
     {"required":["criteria"],"properties":{"type":{"const":"choice"},"criteria":{
      "type":"object","minProperties":2,"maxProperties":255,"propertyNames":{"pattern":"\\S"},
      "additionalProperties":{"type":"string","pattern":"\\S"}}}},
     {"required":["criteria"],"properties":{"type":{"const":"score"},"criteria":{
      "type":"array","minItems":2,"maxItems":255,"items":{"type":"string","pattern":"\\S"}}}}
    ]}
  }
 }
}`

const responseSchema = `{
 "description":"Decision reply before output policy filtering",
 "type":"object","required":["answers","model","usage"],"additionalProperties":false,
 "properties":{
   "answers":{"type":"object","minProperties":1,"maxProperties":255,"propertyNames":{"pattern":"\\S"},
    "additionalProperties":{"type":"object","oneOf":[
    {"required":["noul"],"additionalProperties":false,"properties":{"noul":{"type":"number","minimum":0,"maximum":1}}},
    {"required":["choice","confidence","probabilities"],"additionalProperties":false,"properties":{
     "choice":{"type":"string","pattern":"\\S"},"confidence":{"type":"number","minimum":0,"maximum":1},
     "probabilities":{"type":"object","minProperties":2,"maxProperties":255,"propertyNames":{"pattern":"\\S"},
      "additionalProperties":{"type":"number","minimum":0,"maximum":1}}}},
    {"required":["score","confidence","probabilities"],"additionalProperties":false,"properties":{
     "score":{"type":"number","minimum":0,"maximum":254},"confidence":{"type":"number","minimum":0,"maximum":1},
     "probabilities":{"type":"array","minItems":2,"maxItems":255,"items":{"type":"number","minimum":0,"maximum":1}}}}
   ]}},
  "model":{"type":["string","null"]},
  "usage":{"type":"object","required":["input_tokens","output_tokens"],"additionalProperties":false,
   "properties":{"input_tokens":{"type":["integer","null"],"minimum":0},"output_tokens":{"type":["integer","null"],"minimum":0}}}
 }
}`

// Sencillo v1.3.2 reports a bridge query parse error but still calls the handler.
// Check the header outside its ErrorHandler so the caller receives only one reply.
type bridgeService struct{ micro.Service }
type bridgeGroup struct{ micro.Group }

func (s bridgeService) AddGroup(name string, opts ...micro.GroupOpt) micro.Group {
	return bridgeGroup{s.Service.AddGroup(name, opts...)}
}

func (g bridgeGroup) AddEndpoint(name string, next micro.Handler, opts ...micro.EndpointOpt) error {
	return g.Group.AddEndpoint(name, micro.HandlerFunc(func(r micro.Request) {
		if query := r.Headers().Get("X-NatsBridge-UrlQuery"); query != "" {
			if _, err := url.ParseQuery(query); err != nil {
				_ = r.Error("400", http.StatusText(http.StatusBadRequest), []byte(`{"errors":["invalid X-NatsBridge-UrlQuery"]}`))
				return
			}
		}
		next.Handle(r)
	}), opts...)
}

func (d Decisions) Register(lifetime context.Context, svc micro.Service, base string, app sdnats.AppContext) error {
	group := sdnats.NewRouteGroup(base, "decisions", bridgeService{svc})
	handler := func(ctx context.Context, r micro.Request, h sdnats.HandlerContext) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		if lifetime.Err() != nil {
			return lifetime.Err()
		}
		return d.evaluate(ctx, r, h)
	}
	return group.RegisterRoutes(sdnats.Route{
		Name: "evaluate", Method: http.MethodPost, Ctx: app, Handler: handler,
		Metadata: map[string]string{
			"description":     "Evaluate 1 to 255 questions in any mix of noul, choice, and score. Requires X-Request-ID.",
			"format":          "application/json",
			"request_schema":  requestSchema,
			"response_schema": responseSchema,
		},
	})
}

func (q *request) decode(data []byte, limit int) error {
	if len(data) > limit {
		return errors.New("request exceeds --max-input-bytes")
	}
	// Report positions in wire order. Names and decoder errors can contain private data.
	position := 0
	var questionErr error
	questions := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, dst *engine.Question) error {
		position++
		questionErr = decodeQuestion(dec, dst)
		return questionErr
	})
	if err := json.Unmarshal(data, q, json.RejectUnknownMembers(true), json.WithUnmarshalers(questions)); err != nil {
		if questionErr != nil {
			return fmt.Errorf("questions[%d]: %w", position, questionErr)
		}
		return errors.New("expected one valid JSON request with unique names and only supported fields and types")
	}
	if strings.TrimSpace(q.State) == "" || strings.ContainsRune(q.State, 0) {
		return errors.New("state must contain nonblank text without NUL bytes")
	}
	if len(q.Questions) < 1 || len(q.Questions) > 255 {
		return errors.New("questions must contain 1 to 255 entries")
	}
	return nil
}

func decodeQuestion(dec *jsontext.Decoder, dst *engine.Question) error {
	if strings.TrimSpace(dec.StackPointer().LastToken()) == "" {
		return errors.New("question names must not be blank")
	}
	// Use a distinct type to avoid calling the custom decoder recursively.
	type question engine.Question
	if err := json.UnmarshalDecode(dec, (*question)(dst), json.RejectUnknownMembers(true)); err != nil {
		return errors.New("invalid question object, field or field type")
	}
	if strings.TrimSpace(dst.Instructions) == "" {
		return errors.New("question instructions must not be blank")
	}
	return decodeCriteria(dst)
}

// Convert JSON collections to the concrete types that the provider expects.
func decodeCriteria(q *engine.Question) error {
	switch q.Type {
	case "noul":
		if q.Criteria != nil {
			return errors.New("noul questions do not accept criteria")
		}
	case "choice":
		options, ok := q.Criteria.(map[string]any)
		if !ok || len(options) < 2 || len(options) > 255 {
			return errors.New("choice criteria must contain 2 to 255 named options")
		}
		criteria := make(map[string]string, len(options))
		for name, value := range options {
			description, ok := value.(string)
			if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(description) == "" {
				return errors.New("choice option names and descriptions must be nonblank strings")
			}
			criteria[name] = description
		}
		q.Criteria = criteria
	case "score":
		values, ok := q.Criteria.([]any)
		if !ok || len(values) < 2 || len(values) > 255 {
			return errors.New("score criteria must contain 2 to 255 ordered levels")
		}
		levels := make([]string, len(values))
		for i, value := range values {
			level, ok := value.(string)
			if !ok || strings.TrimSpace(level) == "" {
				return errors.New("score levels must be nonblank strings")
			}
			levels[i] = level
		}
		q.Criteria = levels
	default:
		return errors.New("question type must be noul, choice, or score")
	}
	return nil
}

func (d Decisions) evaluate(ctx context.Context, r micro.Request, _ sdnats.HandlerContext) error {
	var req request
	if err := req.decode(r.Data(), d.MaxBytes); err != nil {
		return sderrors.NewClientError(err, http.StatusBadRequest)
	}
	result, err := d.Provider.Evaluate(ctx, req.State, req.Questions)
	if err != nil {
		return sderrors.NewClientError(errors.New("decision provider failed"), http.StatusBadGateway)
	}
	reply, err := d.output(ctx, result)
	if err != nil {
		return errors.New("output policy evaluation failed")
	}
	return r.RespondJSON(reply)
}

func (d Decisions) output(ctx context.Context, result engine.Response) (any, error) {
	reply := map[string]any{"answers": result.Answers, "model": result.Model, "usage": result.Usage}
	if d.Policy == nil {
		return reply, nil
	}
	return d.Policy.Apply(ctx, "nats", reply)
}
