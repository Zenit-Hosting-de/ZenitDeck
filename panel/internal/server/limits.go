package server

import (
	"crypto/tls"
	"log"
	"net/http"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
)

// connectLimits returns the Connect message limits of a service class: the
// request message limit matches the HTTP body limit of the class (web.MaxBody
// bounds the bytes on the wire, this the decoded message), the response limit
// is http.max_response_bytes for every class. Oversized messages fail with
// resource_exhausted.
func connectLimits(h config.HTTPConfig, large bool) connect.HandlerOption {
	read := h.MaxBodyBytes
	if large {
		read = h.MaxLargeBodyBytes
	}
	return connect.WithHandlerOptions(
		connect.WithReadMaxBytes(int(read)),
		connect.WithSendMaxBytes(h.MaxResponseBytes),
	)
}

// newPublicServer returns the http.Server of the public listener.
//
// ReadTimeout and WriteTimeout stay zero on purpose: they would bound the
// whole request including its body and response, and so end long-lived server
// streams (WatchJob, FollowJournal, WatchResources, pod logs) and WebSockets
// (terminal, pod exec, container logs, gameserver console). Those are bounded
// by auth.max_stream_duration, auth.max_streams_per_user and their own idle
// and duration limits instead. ReadHeaderTimeout covers slow-header clients,
// IdleTimeout only applies between requests (HTTP/2: while no stream is open).
func newPublicServer(h config.HTTPConfig, handler http.Handler, tlsCfg *tls.Config, errLog *log.Logger) *http.Server {
	srv := &http.Server{
		Handler:           handler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: h.ReadHeaderTimeout.Duration,
		IdleTimeout:       h.IdleTimeout.Duration,
		// Also the HTTP/2 SETTINGS_MAX_HEADER_LIST_SIZE.
		MaxHeaderBytes: h.MaxHeaderBytes,
		HTTP2:          &http.HTTP2Config{MaxConcurrentStreams: h.MaxConcurrentStreams},
		ErrorLog:       errLog,
	}
	return srv
}
