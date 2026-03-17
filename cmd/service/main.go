// Command service runs the settlement API and worker.
//
//	service serve   -db DSN -rpc URL -deployment FILE [-listen 127.0.0.1:0]
//	service rebuild -db SOURCE -to EMPTY -rpc URL -deployment FILE [-batch N]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"settlement/chain"
	"settlement/fixtures"
	"settlement/service"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: service serve|rebuild [flags]")
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	dsn := fs.String("db", "", "PostgreSQL connection string")
	to := fs.String("to", "", "rebuild: empty target database")
	batch := fs.Int("batch", 64, "rebuild: blocks per transaction")
	url := fs.String("rpc", "", "JSON-RPC URL")
	dep := fs.String("deployment", "", "deployment manifest")
	listen := fs.String("listen", "127.0.0.1:0", "loopback address for the API")
	fs.Parse(os.Args[2:])
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, *dsn, *url, *dep, *listen)
	case "rebuild":
		err = rebuild(ctx, *dsn, *to, *url, *dep, *batch)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func open(ctx context.Context, dsn, url, depFile string) (*service.Service, *pgxpool.Pool, error) {
	d, err := fixtures.ReadDeployment(depFile)
	if err != nil {
		return nil, nil, err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, nil, err
	}
	c, err := chain.Dial(ctx, url, d.Contracts, d.ChainID)
	if err != nil {
		return nil, nil, err
	}
	s, err := service.New(ctx, pool, c, d)
	return s, pool, err
}

func serve(ctx context.Context, dsn, url, dep, listen string) error {
	s, pool, err := open(ctx, dsn, url, dep)
	if err != nil {
		return err
	}
	defer pool.Close()
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	// The bearer tokens are fixture data sent in clear text.
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing to listen on %s: loopback only", listen)
	}
	l, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	done := make(chan error, 2)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { done <- s.Run(ctx, 20*time.Millisecond) }()
	go func() {
		if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			done <- err
		}
	}()
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"api": "http://" + l.Addr().String()}); err != nil {
		return err
	}
	first := <-done // the worker ends on a signal, or either side failed
	cancel()
	end, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	return errors.Join(first, srv.Shutdown(end))
}

func rebuild(ctx context.Context, dsn, to, url, dep string, batch int) error {
	src, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer src.Close()
	s, pool, err := open(ctx, to, url, dep)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := service.Rebuild(ctx, src, s, batch); err != nil {
		return err
	}
	rep, err := s.Reconcile(ctx, 0)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(rep)
}
