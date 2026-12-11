// Command tollgate runs the gateway.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
	"github.com/pritichaudhariii/tollgate/internal/config"
	"github.com/pritichaudhariii/tollgate/internal/gateway"
)

const usage = `tollgate: a gateway in front of LLM providers

  tollgate serve -config FILE     run the gateway
  tollgate check -config FILE     validate a configuration and exit
  tollgate new-key                print a new API key and the hash to put in the config
  tollgate hash-key KEY           print the hash of an existing key
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "tollgate:", err)
		os.Exit(1)
	}
}

func run(command string, args []string) error {
	switch command {
	case "serve", "check":
		flags := flag.NewFlagSet(command, flag.ExitOnError)
		path := flags.String("config", "tollgate.json", "configuration file")
		_ = flags.Parse(args)
		cfg, err := config.Load(*path)
		if err != nil {
			return err
		}
		if command == "check" {
			fmt.Printf("%s is valid: %d providers, %d models, %d teams\n",
				*path, len(cfg.Providers), len(cfg.Models), len(cfg.Teams))
			return nil
		}
		return serve(cfg)
	case "new-key":
		var raw [24]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return err
		}
		key := "tg_" + hex.EncodeToString(raw[:])
		fmt.Printf("key         %s\nkey_sha256  %s\n", key, config.HashKey(key))
		return nil
	case "hash-key":
		if len(args) != 1 {
			return errors.New("usage: tollgate hash-key KEY")
		}
		fmt.Println(config.HashKey(args[0]))
		return nil
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %q", command)
}

func serve(cfg *config.Config) error {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	gw, err := gateway.New(cfg, clock.Real{}, log)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           gw,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	log.Info("listening", "addr", cfg.Listen, "providers", len(cfg.Providers), "teams", len(cfg.Teams))

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// Let requests in flight finish, then write the ledger to disk.
	log.Info("shutting down")
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = server.Shutdown(shutdown)
	return errors.Join(err, gw.Close())
}
