package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"pipelineforge/internal/config"
	"pipelineforge/internal/repository"
	"pipelineforge/internal/storage/postgres"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	cfg := config.Load()
	db, err := postgres.NewPool(ctx, cfg.PostgresDSN)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancelServices := context.WithCancel(ctx)
	defer cancelServices()
	store := repository.Store{DB: db}
	agent := repository.AgentClient{URL: env("AGENT_URL", "http://localhost:8000"), Client: &http.Client{}}
	brokerQueue := env("REPOSITORY_QUEUE", "repository.analysis.v1")
	address := env("REPOSITORY_ADDR", "127.0.0.1:8080")
	mux := store.API(agent)
	done := make(chan struct{})
	switch role := env("REPOSITORY_ROLE", "api"); role {
	case "api":
		if err := prometheus.Register(store.QueueCollector()); err != nil {
			return err
		}
		go func() {
			defer close(done)
			repository.DispatchLoop(ctx, store, cfg.RabbitURL, brokerQueue)
		}()
	case "worker":
		worker := repository.Worker{Store: store, GitHub: repository.NewGitHub(os.Getenv("GITHUB_TOKEN")), Agent: agent}
		go func() {
			defer close(done)
			worker.Run(ctx, cfg.RabbitURL, brokerQueue)
		}()
		mux = http.NewServeMux()
		address = env("REPOSITORY_ADDR", "127.0.0.1:2113")
	default:
		return errors.New("REPOSITORY_ROLE must be api or worker")
	}
	mux.Handle("GET /metrics", promhttp.Handler())
	server := &http.Server{Addr: address, Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 100 * time.Second, IdleTimeout: 60 * time.Second}
	serverErrors := make(chan error, 1)
	go func() {
		log.Printf("repository service listening on %s", address)
		serverErrors <- server.ListenAndServe()
	}()
	select {
	case err := <-serverErrors:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err := server.Shutdown(shutdown)
		select {
		case <-done:
		case <-shutdown.Done():
		}
		return err
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
