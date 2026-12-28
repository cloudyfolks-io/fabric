package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/cloudyfolks-io/fabric/pkg/handoff"
)

func main() {
	action := flag.String("action", "validate", "validate, verify, prepare, run or remove")
	config := flag.String("config", "/etc/fabric-handoff/config.json", "operator handoff plan")
	namespace := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "namespace of the handoff Lease")
	nb := flag.String("nb", os.Getenv("OVN_NB_ADDR"), "northbound endpoint")
	sb := flag.String("sb", os.Getenv("OVN_SB_ADDR"), "southbound endpoint")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := handoff.Run(ctx, *action, *config, *namespace, *nb, *sb); err != nil {
		log.Fatal(err)
	}
}
