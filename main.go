package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"dont/internal/adminserver"
	"dont/internal/buildinfo"
	"dont/internal/machinerecovery"
	"dont/internal/servicelogs"
	"dont/pkg/configpath"
	"dont/pkg/setting"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == machinerecovery.CommandName {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := machinerecovery.RunRestoreCommand(ctx, os.Args[2:]); err != nil && !errors.Is(err, flag.ErrHelp) {
			log.Fatal(err)
		}
		return
	}

	closeLogs := servicelogs.Start(servicelogs.Config{Root: servicelogs.Root(configpath.Current()), Component: "controller", Version: buildinfo.Current().Version}, false)
	defer closeLogs()
	if err := setting.Validate(); err != nil {
		servicelogs.Fatal(err)
	}
	defaultAddress := fmt.Sprintf("127.0.0.1:%d", setting.HTTPPort)
	address := flag.String("addr", defaultAddress, "HTTP listen address")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Printf("DST Admin API listening on http://%s", *address)
	if err := adminserver.Run(ctx, *address); err != nil {
		servicelogs.Fatalf("serve DST Admin API: %v", err)
	}
}
