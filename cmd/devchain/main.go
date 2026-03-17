// Command devchain runs the local ledger in a separate process.
// It prints the RPC URL as one line of JSON and exits when stdin closes.
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"

	"settlement/devchain"
)

func main() {
	extra := flag.Int("extra-invoices", 0, "additional invoices for load runs")
	cash := flag.Int64("extra-cash", 0, "additional opening cents for buyer B")
	out := flag.String("deployment", "deployment.json", "where to write the deployment manifest")
	flag.Parse()
	if err := run(*extra, *cash, *out); err != nil {
		log.Fatal(err)
	}
}

func run(extra int, cash int64, out string) error {
	c, err := devchain.Start(extra, cash)
	if err != nil {
		return err
	}
	defer c.Close()
	raw, err := json.MarshalIndent(c.Deployment, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, raw, 0o600); err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"rpc": c.URL}); err != nil {
		return err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		io.Copy(io.Discard, os.Stdin)
		stop <- os.Interrupt
	}()
	<-stop
	return nil
}
