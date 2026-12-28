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
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/coderabbit-demo/gev/service"
	"github.com/nats-io/jsm.go/natscontext"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	sdnats "gitlab.com/sencillodev/sencillo-go/transports/nats"
	"go.opentelemetry.io/otel"
)

func newNATS() *cobra.Command {
	c := &cobra.Command{Use: "nats", Short: "Serve decisions on <base-subject>.decisions.POST.evaluate (queue: service-name)",
		Long: `Serve decisions on <base-subject>.decisions.POST.evaluate. The service name sets the queue group.
Each request requires a unique X-Request-ID header. Connect both clients to the same NATS server.
Send 1 to 255 uniquely named questions with nonblank instructions.
Use noul for a probability, choice for named options, or score for ordered levels.
You can mix all three types in one request.
Set the caller timeout to cover all provider attempts and retry delays.`,
		Args: cobra.NoArgs, RunE: startNATS,
		Example: `  gev nats --nats-context dev
  nats --context dev request --timeout=40s -H 'X-Request-ID: {{ID}}' sencillo.services.gev.decisions.POST.evaluate '{
    "state":"Hello","questions":{
      "greeting":{"type":"noul","instructions":"Is this a greeting?"},
      "language":{"type":"choice","instructions":"Identify the language.","criteria":{"en":"English","fr":"French"}},
      "tone":{"type":"score","instructions":"Rate the tone.","criteria":["cold","neutral","warm"]}
    }}'`}
	f := c.Flags()
	f.String("service-name", "gev", "NATS service name and queue group (GEV_SERVICE_NAME)")
	f.String("base-subject", "", "subject prefix (GEV_BASE_SUBJECT; default sencillo.services.<service-name>)")
	f.String("nats-context", "", "NATS CLI context (GEV_NATS_CONTEXT); use alone. Default: selected NATS CLI context, even if USER is unset. If none is selected, use nats://127.0.0.1:4222. Use --nats-context dev to select dev. Use the same context for the caller.")
	f.String("nats-url", "", "comma-separated server URLs; bypass the CLI context (GEV_NATS_URL)")
	f.String("nats-creds", "", "credentials file for a direct connection; excludes JWT (GEV_NATS_CREDS)")
	f.String("nats-jwt", "", "user JWT for a direct connection; requires --nats-seed (GEV_NATS_JWT)")
	f.String("nats-seed", "", "user seed for --nats-jwt (GEV_NATS_SEED)")
	f.String("nats-ca", "", "TLS CA file (GEV_NATS_CA)")
	c.PreRun = bindNATSFlags
	return c
}

func bindNATSFlags(c *cobra.Command, _ []string) {
	v := commandConfig(c)
	for _, key := range []string{"service-name", "base-subject", "nats-context", "nats-url", "nats-creds", "nats-ca", "nats-jwt", "nats-seed"} {
		_ = v.BindPFlag(key, c.Flags().Lookup(key))
	}
}

var serviceNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var subjectPattern = regexp.MustCompile(`^[^.*>\p{Z}\p{Cc}]+(\.[^.*>\p{Z}\p{Cc}]+)*$`)

func validateNATS(v *viper.Viper) error {
	if !serviceNamePattern.MatchString(v.GetString("service-name")) {
		return inputError("--service-name requires one or more ASCII letters, digits, underscores or hyphens")
	}
	if base := v.GetString("base-subject"); base != "" && !subjectPattern.MatchString(base) {
		return inputError("--base-subject requires nonempty dot-separated tokens without whitespace, control characters or wildcards (* or >)")
	}
	if v.GetString("nats-context") != "" {
		for _, key := range []string{"nats-url", "nats-creds", "nats-ca", "nats-jwt", "nats-seed"} {
			if v.GetString(key) != "" {
				return inputError("--nats-context cannot be combined with --" + key + "; check flags, environment and config file")
			}
		}
	}
	jwt, seed := v.GetString("nats-jwt"), v.GetString("nats-seed")
	if (jwt == "") != (seed == "") {
		return inputError("supply --nats-jwt and --nats-seed together")
	}
	if jwt != "" && v.GetString("nats-creds") != "" {
		return inputError("--nats-creds cannot be combined with --nats-jwt and --nats-seed")
	}
	return nil
}

const shutdownTimeout = 40 * time.Second

type natsDialFunc func(string, ...nats.Option) (*nats.Conn, error)

func connectNATS(v *viper.Viper, closed chan struct{}, denied chan<- struct{}) (*nats.Conn, error) {
	return dialNATS(v, natscontext.Connect, nats.Connect,
		nats.ClosedHandler(func(*nats.Conn) { close(closed) }),
		nats.DrainTimeout(shutdownTimeout),
		// Permission violations can arrive without a subscription. Micro cannot match those.
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			if errors.Is(err, nats.ErrPermissionViolation) {
				select {
				case denied <- struct{}{}:
				default:
				}
			}
		}))
}

func dialNATS(v *viper.Viper, contextDial, directDial natsDialFunc, extra ...nats.Option) (*nats.Conn, error) {
	opts := append(extra, nats.Name(v.GetString("service-name")))
	url, creds, ca := v.GetString("nats-url"), v.GetString("nats-creds"), v.GetString("nats-ca")
	jwt := v.GetString("nats-jwt")
	if ca != "" {
		opts = append(opts, nats.RootCAs(ca))
	}
	name := v.GetString("nats-context")
	if name != "" || (url == "" && creds == "" && jwt == "") {
		nc, err := contextDial(name, opts...)
		if err != nil {
			// This version of natscontext has no sentinel for an unknown context.
			if strings.HasPrefix(err.Error(), "unknown context ") {
				if name == "" {
					return nil, inputError("cannot load selected NATS context: context not found")
				}
				return nil, inputError(fmt.Sprintf("cannot load NATS context %q: context not found", name))
			}
			return nil, natsConnectionError(err)
		}
		return nc, nil
	}
	if url == "" {
		url = nats.DefaultURL
	}
	if creds != "" {
		opts = append(opts, nats.UserCredentials(creds))
	}
	if jwt != "" {
		opts = append(opts, nats.UserJWTAndSeed(jwt, v.GetString("nats-seed")))
	}
	nc, err := directDial(url, opts...)
	if err != nil {
		return nil, natsConnectionError(err)
	}
	return nc, nil
}

// NATS errors can contain a server URL, credentials or certificate paths.
func natsConnectionError(err error) error {
	var network *net.OpError
	var path *os.PathError
	switch {
	case errors.Is(err, nats.ErrAuthorization), errors.Is(err, nats.ErrAuthExpired), errors.Is(err, nats.ErrAuthRevoked), errors.Is(err, nats.ErrAccountAuthExpired):
		return inputError("cannot connect to NATS: authentication failed; check credentials and account access")
	case strings.HasPrefix(err.Error(), "nats: error loading or parsing rootCA file:"):
		return inputError("cannot read NATS CA file; check --nats-ca or the context CA path and file permissions")
	case strings.HasPrefix(err.Error(), "nats: failed to parse root certificate"):
		return inputError("cannot parse NATS CA file; supply a PEM certificate")
	case errors.As(err, &path):
		return inputError("cannot read NATS credentials or client certificate; check file paths and permissions")
	case errors.Is(err, nats.ErrTLS), errors.Is(err, nats.ErrSecureConnRequired), errors.Is(err, nats.ErrSecureConnWanted):
		return inputError("cannot connect to NATS: TLS failed; check server TLS settings and certificates")
	case errors.Is(err, nats.ErrNoServers), errors.Is(err, nats.ErrTimeout), errors.As(err, &network):
		return inputError("cannot connect to NATS: server unavailable; check the server address and network access")
	default:
		return inputError("cannot connect to NATS; check the server URL and credential format")
	}
}

func startNATS(cmd *cobra.Command, _ []string) error {
	var cfg decisionConfig
	if err := cfg.load(cmd); err != nil {
		return err
	}
	v := commandConfig(cmd)
	if err := validateNATS(v); err != nil {
		return err
	}
	name, base := v.GetString("service-name"), v.GetString("base-subject")
	if base == "" {
		base = "sencillo.services." + name
	}
	out := cmd.ErrOrStderr()
	if v.GetBool("quiet") {
		out = io.Discard
	}
	logger := slog.New(slog.NewJSONHandler(out, nil))
	closed := make(chan struct{})
	denied := make(chan struct{}, 1)
	nc, err := connectNATS(v, closed, denied)
	if err != nil {
		return err
	}
	defer nc.Close()
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	svc, err := micro.AddService(nc, micro.Config{
		Name: name, Version: "1.0.0",
		DoneHandler: func(micro.Service) { close(done) },
	})
	if err != nil {
		return errors.New("cannot start NATS service")
	}
	defer svc.Stop()
	// Let active requests finish after the signal. Cancel them when the drain ends.
	requests, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	d := service.Decisions{Provider: cfg.provider, MaxBytes: cfg.maxBytes, Policy: cfg.policy}
	app := sdnats.AppContext{Conn: nc, Logger: logger, Tracer: otel.Tracer("gev"), Propagator: otel.GetTextMapPropagator()}
	if err := d.Register(requests, svc, base, app); err != nil {
		return errors.New("cannot register NATS endpoint")
	}
	endpoints := svc.Info().Endpoints
	if len(endpoints) != 1 {
		return errors.New("NATS endpoint unavailable; check subscription permissions")
	}
	logger.Info("serving decisions", "subject", endpoints[0].Subject, "queue", endpoints[0].QueueGroup)
	return waitNATS(ctx, nc, closed, done, denied)
}

func waitNATS(ctx context.Context, nc *nats.Conn, closed, done, denied <-chan struct{}) error {
	var cause error
	select {
	case <-ctx.Done():
	case <-done:
		cause = errors.New("NATS service stopped unexpectedly; check subscription permissions")
	case <-denied:
		cause = errors.New("NATS permission denied; check service subscription and reply permissions")
	case <-closed:
		return errors.New("NATS connection closed")
	}
	return errors.Join(cause, drainNATS(nc, closed, shutdownTimeout))
}

func drainNATS(nc *nats.Conn, closed <-chan struct{}, timeout time.Duration) error {
	// Drain subscriptions first. NATS flushes replies before the close callback.
	if err := nc.Drain(); err != nil {
		return errors.New("cannot drain NATS connection")
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-closed:
		if errors.Is(nc.LastError(), nats.ErrDrainTimeout) {
			return nats.ErrDrainTimeout
		}
		return nil
	case <-timer.C:
		return nats.ErrDrainTimeout
	}
}
