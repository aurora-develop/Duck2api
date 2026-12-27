package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"aurora/initialize"

	"github.com/cloudflare/tableflip"
	"github.com/gin-gonic/gin"
	"github.com/subosito/gotenv"
)

func main() {
	if err := gotenv.Load(".env"); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Fatal("failed to load .env")
	}
	gin.SetMode(gin.ReleaseMode)
	router := initialize.RegisterRouter()
	host := os.Getenv("SERVER_HOST")
	port := os.Getenv("SERVER_PORT")
	tlsCert := os.Getenv("TLS_CERT")
	tlsKey := os.Getenv("TLS_KEY")

	if host == "" {
		host = "0.0.0.0"
	}
	if port == "" {
		port = os.Getenv("PORT")
		if port == "" {
			port = "8080"
		}
	}

	if len(host) > 1 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	server := &http.Server{Addr: net.JoinHostPort(host, port), Handler: router}
	if tlsCert != "" && tlsKey != "" {
		cert, err := tls.LoadX509KeyPair(tlsCert, tlsKey)
		if err != nil {
			log.Fatal(err)
		}
		server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	if err := serve(server); err != nil {
		log.Fatal(err)
	}
}

func serve(server *http.Server) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listen := net.Listen
	var upgraded <-chan struct{}
	upgrader, err := tableflip.New(tableflip.Options{})
	if err != nil && !errors.Is(err, tableflip.ErrNotSupported) {
		return err
	}
	if upgrader != nil {
		defer upgrader.Stop()
		listen = upgrader.Listen
		upgraded = upgrader.Exit()
	}
	listener, err := listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	defer listener.Close()

	serveErr := make(chan error, 1)
	go func() {
		if server.TLSConfig != nil {
			serveErr <- server.ServeTLS(listener, "", "")
		} else {
			serveErr <- server.Serve(listener)
		}
	}()
	if upgrader != nil {
		reload := make(chan os.Signal, 1)
		signal.Notify(reload, syscall.SIGHUP)
		defer signal.Stop(reload)
		if err := upgrader.Ready(); err != nil {
			server.Close()
			return err
		}
		go handleReload(ctx, upgrader, reload)
	}

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		if upgrader != nil {
			upgrader.Stop()
		}
	case <-upgraded:
	}
	stop()
	drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return server.Shutdown(drain)
}

func handleReload(ctx context.Context, upgrader *tableflip.Upgrader, reload <-chan os.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-upgrader.Exit():
			return
		case <-reload:
			if err := upgrader.Upgrade(); err != nil {
				log.Printf("upgrade failed: %v", err)
			}
		}
	}
}
