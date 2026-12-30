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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/coderabbit-demo/gev/engine"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const schemaVersion = engine.SchemaVersion

type exitError struct {
	code    int
	kind    string
	message string
	cause   error
}

func (e *exitError) Unwrap() error { return e.cause }
func (e *exitError) Error() string { return e.message }
func inputError(message string) error {
	return &exitError{code: 2, kind: "input_error", message: message}
}
func providerError() error {
	return &exitError{code: 4, kind: "provider_error", message: "semantic provider request failed"}
}

func configError(file string, err error) error {
	// Parser diagnostics can include values from the configuration file.
	action, detail := "read", "I/O error"
	var parse viper.ConfigParseError
	var unsupported viper.UnsupportedConfigError
	var path *os.PathError
	switch {
	case errors.As(err, &parse):
		action, detail = "parse", "invalid syntax"
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			detail = fmt.Sprintf("invalid JSON at byte %d", syntax.Offset)
		}
	case errors.As(err, &unsupported):
		action, detail = "parse", "unsupported file format"
	case errors.Is(err, os.ErrNotExist):
		detail = "file not found"
	case errors.As(err, &path):
		detail = path.Err.Error()
	}
	return &exitError{code: 2, kind: "input_error", message: fmt.Sprintf("cannot %s config file %q: %s", action, file, detail), cause: err}
}

var rootCmd = newRoot()

type configContextKey struct{}

func commandConfig(cmd *cobra.Command) *viper.Viper {
	return cmd.Context().Value(configContextKey{}).(*viper.Viper)
}

func environmentValue(name string) string {
	v := viper.New()
	v.SetEnvPrefix("GEV")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()
	return v.GetString(name)
}

func newRoot() *cobra.Command {
	v := viper.New()
	v.SetEnvPrefix("GEV")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()
	r := &cobra.Command{
		Use: "gev", Short: "Typed decisions for Unix pipelines and CI",
		SilenceUsage: true, SilenceErrors: true,
	}
	r.SetContext(context.WithValue(context.Background(), configContextKey{}, v))
	r.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return inputError(err.Error()) })
	rootFlags(r)
	r.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		bindRootFlags(cmd)
		file := v.GetString("config")
		if file != "" {
			v.SetConfigFile(file)
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return inputError("cannot locate home directory for config file")
			}
			v.AddConfigPath(home)
			v.SetConfigName(".gev")
		}
		if err := v.ReadInConfig(); err != nil {
			var notFound viper.ConfigFileNotFoundError
			if file != "" || !errors.As(err, &notFound) {
				return configError(v.ConfigFileUsed(), err)
			}
		}
		return nil
	}
	r.AddCommand(newEval(), newChoose(), newScore(), newFilter(), newExtract(), newGuard("guard"), newGuard("check"), newNATS())
	return r
}

func Execute() {
	err := rootCmd.Execute()
	if err == nil {
		return
	}
	var status *exitError
	if !errors.As(err, &status) {
		status = &exitError{code: 2, kind: "input_error", message: err.Error()}
	}
	args := os.Args[1:]
	if status.kind != "" && !hasArg(args, "--quiet") {
		command := ""
		for _, arg := range args {
			if arg == "eval" || arg == "choose" || arg == "score" || arg == "filter" || arg == "extract" || arg == "guard" || arg == "check" || arg == "nats" {
				command = arg
				break
			}
		}
		writeError(os.Stderr, command, hasArg(args, "--json"), status)
	}
	os.Exit(status.code)
}

func hasArg(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag {
			return true
		}
	}
	return false
}

func writeError(w io.Writer, command string, machine bool, status *exitError) {
	if machine {
		_ = json.NewEncoder(w).Encode(map[string]any{"schema_version": schemaVersion, "command": command, "error": map[string]string{"kind": status.kind, "message": status.message}})
	} else {
		fmt.Fprintf(w, "gev: %s\n", status.message)
	}
}
