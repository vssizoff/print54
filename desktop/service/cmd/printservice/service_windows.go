//go:build windows

package main

import (
	"context"
	"log/slog"
	"os"

	"golang.org/x/sys/windows/svc"
)

const windowsServiceName = "Print54Service"

type windowsService struct {
	log *slog.Logger
}

func (s *windowsService) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan bool, 1)
	go func() {
		done <- runServiceContext(ctx)
	}()

	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case c := <-requests:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				ok := <-done
				if !ok {
					return false, 1
				}
				return false, 0
			}
		case ok := <-done:
			if !ok {
				return false, 1
			}
			return false, 0
		}
	}
}

func maybeRunAsWindowsService() bool {
	isService, err := svc.IsWindowsService()
	if err != nil || !isService {
		return false
	}
	log := newLogger()
	if err := svc.Run(windowsServiceName, &windowsService{log: log}); err != nil {
		log.Error("windows service failed", "error", err)
		os.Exit(1)
	}
	return true
}
