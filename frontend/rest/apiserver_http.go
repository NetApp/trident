// Copyright 2022 NetApp, Inc. All Rights Reserved.

package rest

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/core"
	. "github.com/netapp/trident/logging"
)

var orchestrator core.Orchestrator

// boundAddress records the address of the most recent listener a server bound in Activate. It lets
// callers that configure port 0 find the port the server is actually using.
type boundAddress struct {
	lock sync.RWMutex
	addr string
}

func (b *boundAddress) set(addr string) {
	b.lock.Lock()
	defer b.lock.Unlock()
	b.addr = addr
}

// Address returns the address the server is listening on, or an empty string if it has not been
// activated.
func (b *boundAddress) Address() string {
	b.lock.RLock()
	defer b.lock.RUnlock()
	return b.addr
}

type APIServerHTTP struct {
	boundAddress
	server *http.Server
}

func NewHTTPServer(p core.Orchestrator, address, port string, writeTimeout time.Duration) *APIServerHTTP {
	orchestrator = p

	apiServer := &APIServerHTTP{
		server: &http.Server{
			Addr:         fmt.Sprintf("%s:%s", address, port),
			Handler:      NewRouter(false),
			ReadTimeout:  config.HTTPTimeout,
			WriteTimeout: writeTimeout,
		},
	}

	Log().WithField("address", apiServer.server.Addr).Info("Initializing HTTP REST frontend.")

	return apiServer
}

// Activate binds the server's address and starts serving in the background. A failure to bind is
// returned to the caller.
func (s *APIServerHTTP) Activate() error {
	Log().WithField("address", s.server.Addr).Info("Activating HTTP REST frontend.")

	listener, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return fmt.Errorf("could not listen on %s: %w", s.server.Addr, err)
	}
	s.set(listener.Addr().String())

	go func() {
		err := s.server.Serve(listener)
		if err == http.ErrServerClosed {
			Log().WithField("address", s.server.Addr).Info("HTTP REST frontend server has closed.")
		} else if err != nil {
			Log().Fatal(err)
		}
	}()
	return nil
}

func (s *APIServerHTTP) Deactivate() error {
	Log().WithField("address", s.server.Addr).Info("Deactivating HTTP REST frontend.")
	ctx, cancel := context.WithTimeout(context.Background(), config.HTTPTimeout)
	defer cancel()
	return s.server.Shutdown(ctx)
}

func (s *APIServerHTTP) GetName() string {
	return "HTTP REST"
}

func (s *APIServerHTTP) Version() string {
	return config.OrchestratorAPIVersion
}
