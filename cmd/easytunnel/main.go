package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"easytunnel/internal/agent"
	"easytunnel/internal/config"
	controlserver "easytunnel/internal/control/server"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "server":
		if err := runServer(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "agent":
		if err := runAgent(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "genkey":
		if err := runGenKey(); err != nil {
			log.Fatal(err)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func runServer(args []string) error {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	configPath := fs.String("config", "server.yaml", "path to server config")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadServerConfig(*configPath)
	if err != nil {
		return err
	}

	srv, err := controlserver.New(cfg)
	if err != nil {
		return err
	}
	defer srv.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("easytunnel server listening on %s", cfg.ListenAddress)
	return srv.Run(ctx)
}

func runAgent(args []string) error {
	if len(args) == 0 {
		return errors.New("missing agent subcommand: use 'agent up', 'agent status' or 'agent down'")
	}

	switch args[0] {
	case "up":
		fs := flag.NewFlagSet("agent up", flag.ContinueOnError)
		configPath := fs.String("config", "client.yaml", "path to client config")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}

		cfg, err := config.LoadClientConfig(*configPath)
		if err != nil {
			return err
		}

		runner := agent.New(cfg)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runner.Run(ctx)
	case "status":
		fs := flag.NewFlagSet("agent status", flag.ContinueOnError)
		configPath := fs.String("config", "client.yaml", "path to client config")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}

		report, err := agent.LoadStatus(*configPath)
		if err != nil {
			return err
		}
		fmt.Print(report.FormatText())
		return nil
	case "down":
		fs := flag.NewFlagSet("agent down", flag.ContinueOnError)
		configPath := fs.String("config", "client.yaml", "path to client config")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}

		cfg, err := config.LoadClientConfig(*configPath)
		if err != nil {
			return err
		}

		runner := agent.New(cfg)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runner.Down(ctx)
	default:
		return fmt.Errorf("unknown agent subcommand %q", args[0])
	}
}

func runGenKey() error {
	curve := ecdh.X25519()
	privateKey, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}

	fmt.Printf("private_key: %s\n", base64.StdEncoding.EncodeToString(privateKey.Bytes()))
	fmt.Printf("public_key: %s\n", base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()))
	return nil
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: easytunnel <server|agent|genkey> [args]")
	fmt.Fprintln(os.Stderr, "       easytunnel agent <up|status|down> [args]")
}
