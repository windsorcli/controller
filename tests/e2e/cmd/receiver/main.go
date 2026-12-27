// Command receiver accepts the alerts of the controller and writes them to the
// ConfigMap alerts, so a test can assert on them.
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
	"github.com/windsorcli/controller/tests/e2e/internal/receiver"
)

func main() {
	log.SetLogger(logr.Discard())
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "receiver:", err)
		os.Exit(1)
	}
}

func run() error {
	cluster, err := config.GetConfig()
	if err != nil {
		return err
	}
	c, err := client.New(cluster, client.Options{})
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              ":8080",
		Handler:           &receiver.Receiver{Client: c, Namespace: contract.DefaultNamespace, Key: []byte(os.Getenv("WEBHOOK_KEY"))},
		ReadHeaderTimeout: 10 * time.Second,
	}
	return server.ListenAndServe()
}
