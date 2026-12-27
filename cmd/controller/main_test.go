package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/kube"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		err     error
		started bool
		code    int
		stdout  string
		stderr  string
	}{
		{"starts", []string{"--runner-image=runner:1"}, nil, true, 0, "", ""},
		{"start fails", []string{"--runner-image=runner:1"}, errors.New("no cluster"), true, 1, "", "no cluster"},
		{"version", []string{"--version"}, nil, false, 0, "controller dev (unknown)\n", ""},
		{"help", []string{"-h"}, nil, false, 0, "", "-runner-image"},
		{"no image", nil, nil, false, 2, "", "--runner-image is missing"},
		{"unknown flag", []string{"--nope"}, nil, false, 2, "", "nope"},
		{"positional argument", []string{"--runner-image=runner:1", "serve"}, nil, false, 2, "", `unexpected argument "serve"`},
		{"wrong memory", []string{"--runner-image=runner:1", "--job-memory=much"}, nil, false, 2, "", "job-memory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			started := false

			code := run(t.Context(), tt.args, &stdout, &stderr, func(context.Context, kube.Options) error {
				started = true
				return tt.err
			})

			if code != tt.code || started != tt.started {
				t.Errorf("run() = %d and started is %t, want %d and %t", code, started, tt.code, tt.started)
			}
			if stdout.String() != tt.stdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.stdout)
			}
			if !strings.Contains(stderr.String(), tt.stderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.stderr)
			}
		})
	}
}

func TestSettings(t *testing.T) {
	var got kube.Options
	var out strings.Builder
	args := []string{"--runner-image=runner:1", "--namespace=flux", "--job-memory=2Gi", "--plan-timeout=3m"}

	run(t.Context(), args, &out, &out, func(_ context.Context, o kube.Options) error {
		got = o
		return nil
	})

	if got.Namespace != "flux" || got.Service != "windsor-controller" || got.EndpointAddress != ":8443" || got.Log == nil {
		t.Errorf("the options are %+v", got)
	}
	if got.UnusedSecretAge != time.Hour {
		t.Errorf("an unused Secret stays for %s, want an hour", got.UnusedSecretAge)
	}
	job := got.Job
	if job.Image != "runner:1" || job.Memory.String() != "2Gi" || job.PlanTimeout != 3*time.Minute || job.ApplyTimeout != time.Hour {
		t.Errorf("the options of the Jobs are %+v", job)
	}
}
