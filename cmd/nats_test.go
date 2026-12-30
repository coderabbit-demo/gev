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

package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coderabbit-demo/gev/engine"
	"github.com/nats-io/jsm.go/natscontext"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const testSubject = "sencillo.services.gev.decisions.POST.evaluate"

func testNATSServer(t *testing.T, permissions *server.Permissions) *server.Server {
	t.Helper()
	opts := &server.Options{Host: "127.0.0.1", Port: -1, NoSigs: true}
	if permissions != nil {
		opts.Users = []*server.User{{Username: "worker", Permissions: permissions}}
		opts.NoAuthUser = "worker"
	}
	s, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	t.Cleanup(s.Shutdown)
	if !s.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS did not start")
	}
	return s
}

func TestDeniedSubscription(t *testing.T) {
	s := testNATSServer(t, &server.Permissions{Subscribe: &server.SubjectPermission{Deny: []string{testSubject}}})
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{"CONFIG", "NATS_CONTEXT", "NATS_CREDS", "NATS_CA", "NATS_JWT", "NATS_SEED", "SERVICE_NAME", "BASE_SUBJECT", "OUTPUT_POLICY"} {
		t.Setenv("GEV_"+key, "")
	}
	root := newRoot()
	ctx, cancel := context.WithTimeout(root.Context(), 5*time.Second)
	defer cancel()
	root.SetArgs([]string{"nats", "--nats-url", s.ClientURL()})
	err := root.ExecuteContext(ctx)
	if err == nil || !strings.Contains(err.Error(), "permission") || ctx.Err() != nil {
		t.Fatalf("expected prompt permission error, got %v", err)
	}
}

func TestNATSStartupErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	for _, key := range []string{"CONFIG", "NATS_CONTEXT", "NATS_URL", "NATS_CREDS", "NATS_CA", "NATS_JWT", "NATS_SEED", "SERVICE_NAME", "BASE_SUBJECT", "OUTPUT_POLICY"} {
		t.Setenv("GEV_"+key, "")
	}
	t.Setenv("GEV_TOKEN", "private-token")
	s := testNATSServer(t, &server.Permissions{})
	authURL := strings.Replace(s.ClientURL(), "://", "://private-user:private-password@", 1)
	offline := testNATSServer(t, nil)
	offlineURL := offline.ClientURL()
	offline.Shutdown()
	offline.WaitForShutdown()
	tt := []struct {
		name string
		args []string
		want string
	}{
		{"missing context", []string{"--nats-context", "nonexistent"}, `cannot load NATS context "nonexistent": context not found`},
		{"missing CA", []string{"--nats-ca", filepath.Join(home, "private-ca.pem"), "--nats-url", authURL}, "cannot read NATS CA file"},
		{"authentication", []string{"--nats-url", authURL}, "authentication failed"},
		{"offline", []string{"--nats-url", offlineURL}, "server unavailable"},
	}
	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			root := newRoot()
			ctx, cancel := context.WithTimeout(root.Context(), 3*time.Second)
			defer cancel()
			var output bytes.Buffer
			root.SetErr(&output)
			root.SetOut(&output)
			root.SetArgs(append([]string{"nats"}, v.args...))
			err := root.ExecuteContext(ctx)
			if err == nil {
				t.Fatal("expected startup failure")
			}
			if strings.Contains(err.Error()+output.String(), "private-") {
				t.Fatal("startup error exposed a private value")
			}
			if !strings.Contains(err.Error(), v.want) {
				t.Fatalf("expected %q, got %v", v.want, err)
			}
		})
	}
}

func TestUnexpectedServiceStop(t *testing.T) {
	s := testNATSServer(t, nil)
	closed, done := make(chan struct{}), make(chan struct{})
	nc, err := nats.Connect(s.ClientURL(), nats.ClosedHandler(func(*nats.Conn) { close(closed) }))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	svc, err := micro.AddService(nc, micro.Config{Name: "worker", Version: "1.0.0", DoneHandler: func(micro.Service) { close(done) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Stop(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := waitNATS(ctx, nc, closed, done, nil); err == nil || !strings.Contains(err.Error(), "stopped unexpectedly") {
		t.Fatalf("expected unexpected stop error, got %v", err)
	}
}

func TestNATSSignalDrain(t *testing.T) {
	// Send SIGTERM only to the child running the command.
	if os.Getenv("GEV_TEST_WORKER") == "1" {
		root := newRoot()
		root.SetArgs([]string{"nats"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return
	}
	s := testNATSServer(t, nil)
	started, release := make(chan struct{}, 1), make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
			io.WriteString(w, `{"answers":{
				"q":{"noul":0.75},
				"kind":{"choice":"hi","confidence":0.9,"probabilities":{"hi":0.9,"bye":0.1}},
				"quality":{"score":0.8,"confidence":0.8,"probabilities":[0.2,0.8]}
			}}`)
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	nc, err := nats.Connect(s.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNATSSignalDrain$")
	child.Env = []string{"HOME=" + t.TempDir(), "GEV_TEST_WORKER=1", "GEV_NATS_URL=" + s.ClientURL(), "GEV_API_URL=" + api.URL, "GEV_RETRIES=0"}
	var log bytes.Buffer
	child.Stderr = &log
	child.Stdout = &log
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		if child.ProcessState == nil {
			_ = child.Wait()
		}
		if t.Failed() {
			t.Log(log.String())
		}
	}()
	reply, err := nc.SubscribeSync(nats.NewInbox())
	if err != nil {
		t.Fatal(err)
	}
	msg := nats.NewMsg(testSubject)
	msg.Reply = reply.Subject
	msg.Header.Set("X-Request-ID", "drain-test")
	msg.Data = []byte(`{"state":"hello","questions":{
		"q":{"type":"noul","instructions":"greeting?"},
		"kind":{"type":"choice","instructions":"classify","criteria":{"hi":"greeting","bye":"farewell"}},
		"quality":{"type":"score","instructions":"rate","criteria":["poor","good"]}
	}}`)
	for !s.GlobalAccount().SubscriptionInterest(testSubject) {
		select {
		case <-ctx.Done():
			t.Fatal("service did not subscribe")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := nc.PublishMsg(msg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("provider did not start")
	}
	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// Wait for the service subscriptions to drain before releasing the provider.
	for s.GlobalAccount().SubscriptionInterest(testSubject) {
		select {
		case <-ctx.Done():
			t.Fatal("service still subscribed")
		case <-time.After(10 * time.Millisecond):
		}
	}
	close(release)
	resp, err := reply.NextMsg(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"noul":0.75`, `"choice":"hi"`, `"score":0.8`, `"probabilities":[0.2,0.8]`} {
		if !strings.Contains(string(resp.Data), want) {
			t.Fatalf("expected %s in reply %s", want, resp.Data)
		}
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestNATSConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gev.json")
	if err := os.WriteFile(file, []byte(`{"model":"file","retries":1,"service-name":"workers","token":"file"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEV_TOKEN", "secret")
	t.Setenv("GEV_MODEL", "env")
	t.Setenv("GEV_TIMEOUT", "3")
	t.Setenv("GEV_NATS_CREDS", "test.creds")
	t.Setenv("GEV_RETRIES", "")
	t.Setenv("GEV_SERVICE_NAME", "")
	root := newRoot()
	c, _, err := root.Find([]string{"nats"})
	if err != nil {
		t.Fatal(err)
	}
	c.RunE = func(cmd *cobra.Command, _ []string) error {
		var cfg decisionConfig
		if err := cfg.load(cmd); err != nil {
			return err
		}
		client := cfg.provider.(*engine.Client)
		if client.Model != "flag" || client.Timeout != 3*time.Second || client.Retries != 1 || client.APIKey != "secret" {
			t.Fatal("incorrect provider settings")
		}
		v := commandConfig(cmd)
		if v.GetString("service-name") != "workers" || v.GetString("nats-creds") != "test.creds" || v.GetString("base-subject") != "custom" {
			t.Fatal("incorrect NATS settings")
		}
		return nil
	}
	root.SetArgs([]string{"nats", "--config", file, "--model", "flag", "--base-subject", "custom"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
}

func TestNATSValidation(t *testing.T) {
	tt := []struct{ key, value string }{
		{"service-name", "bad.name"}, {"service-name", ""}, {"service-name", "bad name"},
		{"base-subject", ".foo"}, {"base-subject", "foo."}, {"base-subject", "foo..bar"},
		{"base-subject", "foo.*"}, {"base-subject", "foo.>"}, {"base-subject", "foo\nbar"},
		{"base-subject", "foo\x00bar"}, {"base-subject", "foo\u00a0bar"},
	}
	for _, v := range tt {
		t.Run(v.key+"/"+v.value, func(t *testing.T) {
			cfg := viper.New()
			cfg.Set("service-name", "gev_1-test")
			cfg.Set("base-subject", "custom.prefix")
			if err := validateNATS(cfg); err != nil {
				t.Fatal(err)
			}
			cfg.Set(v.key, v.value)
			if err := validateNATS(cfg); err == nil || !strings.Contains(err.Error(), "--"+v.key) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestNATSContextConflict(t *testing.T) {
	for _, key := range []string{"nats-url", "nats-creds", "nats-ca", "nats-jwt", "nats-seed"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("GEV_NATS_URL", "")
			t.Setenv("GEV_NATS_CREDS", "")
			t.Setenv("GEV_NATS_CA", "")
			t.Setenv("GEV_NATS_JWT", "")
			t.Setenv("GEV_NATS_SEED", "")
			t.Setenv("GEV_NATS_CONTEXT", "dev")
			root := newRoot()
			root.SetArgs([]string{"nats", "--" + key, "private-value"})
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), "--nats-context") || !strings.Contains(err.Error(), "--"+key) || strings.Contains(err.Error(), "private-value") {
				t.Fatal("expected redacted conflict error")
			}
		})
	}
}

func TestNATSContextHelp(t *testing.T) {
	help := strings.Join(strings.Fields(newNATS().UsageString()), " ")
	for _, text := range []string{"selected NATS CLI context", "even if USER is unset", "If none is selected, use " + nats.DefaultURL, "--nats-context dev", "same context for the caller"} {
		if !strings.Contains(help, text) {
			t.Errorf("NATS help does not contain %q", text)
		}
	}
}

func TestNATSCLIContexts(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("USER", "")
	if err := os.Unsetenv("USER"); err != nil {
		t.Fatal(err)
	}
	empty, err := natscontext.New("", true)
	if err != nil {
		t.Fatal(err)
	}
	if empty.ServerURL() != nats.DefaultURL {
		t.Fatalf("expected %s without a selection, got %s", nats.DefaultURL, empty.ServerURL())
	}
	selected := testNATSServer(t, nil)
	named := testNATSServer(t, nil)
	direct := testNATSServer(t, nil)
	for name, s := range map[string]*server.Server{"selected": selected, "dev": named} {
		ctx, err := natscontext.New(name, false, natscontext.WithServerURL(s.ClientURL()))
		if err != nil {
			t.Fatal(err)
		}
		if err := ctx.Save(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := natscontext.SelectContext("selected"); err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name, context, url string
		want               *server.Server
	}{
		{name: "selected without USER", want: selected},
		{name: "named", context: "dev", want: named},
		{name: "direct override", url: direct.ClientURL(), want: direct},
	}
	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			cfg := viper.New()
			cfg.Set("service-name", "worker")
			cfg.Set("nats-context", v.context)
			cfg.Set("nats-url", v.url)
			nc, err := connectNATS(cfg, make(chan struct{}), make(chan struct{}, 1))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(nc.Close)
			if got := nc.ConnectedServerId(); got != v.want.ID() {
				t.Fatalf("expected server %s, got %s", v.want.ID(), got)
			}
			if nc.Opts.Name != "worker" {
				t.Errorf("expected connection name worker, got %q", nc.Opts.Name)
			}
		})
	}
}

func TestDialNATS(t *testing.T) {
	const urls = "nats://one:4222,nats://two:4222"
	creds := filepath.Join(t.TempDir(), "test.creds")
	if err := os.WriteFile(creds, []byte("-----BEGIN NATS USER JWT-----\ntoken\n------END NATS USER JWT------\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name, context, url, creds, jwt, seed string
		invalid                              bool
		want                                 string
	}{
		{name: "selected", want: "context:"},
		{name: "named", context: "dev", want: "context:dev"},
		{name: "servers", url: urls, want: "direct:" + urls},
		{name: "credentials", creds: creds, want: "direct:" + nats.DefaultURL},
		{name: "JWT", jwt: "token", seed: "seed", url: urls, want: "direct:" + urls},
		{name: "missing seed", jwt: "token", invalid: true},
		{name: "missing JWT", seed: "seed", invalid: true},
		{name: "mixed authentication", creds: "test.creds", jwt: "token", seed: "seed", invalid: true},
	}
	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			cfg := viper.New()
			cfg.Set("service-name", "worker")
			cfg.Set("nats-context", v.context)
			cfg.Set("nats-url", v.url)
			cfg.Set("nats-creds", v.creds)
			cfg.Set("nats-jwt", v.jwt)
			cfg.Set("nats-seed", v.seed)
			err := validateNATS(cfg)
			if (err != nil) != v.invalid {
				t.Fatalf("unexpected validation result: %v", err)
			}
			if v.invalid {
				return
			}
			var got string
			fake := func(prefix string) natsDialFunc {
				return func(target string, opts ...nats.Option) (*nats.Conn, error) {
					got += prefix + target
					var o nats.Options
					for _, opt := range opts {
						if err := opt(&o); err != nil {
							t.Fatal(err)
						}
					}
					auth := v.jwt != "" || v.creds != ""
					if o.Name != "worker" || (o.UserJWT != nil) != auth || (o.SignatureCB != nil) != auth {
						t.Fatal("incorrect name or authentication options")
					}
					if v.jwt != "" {
						if token, err := o.UserJWT(); err != nil || token != v.jwt {
							t.Fatal("incorrect JWT")
						}
					}
					return nil, nil
				}
			}
			_, err = dialNATS(cfg, fake("context:"), fake("direct:"))
			if err != nil || got != v.want {
				t.Fatalf("want %q, got %q, error %v", v.want, got, err)
			}
		})
	}
}
