// Package routes registers Control Plane HTTP routes on the Laravel Go router.
package routes

import (
	"net/http"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	cpweb "github.com/buildytech/control-plane/internal/web"
)

// Register mounts every Control Plane HTTP surface on r while preserving raw request bodies
// for HMAC-signed webhooks and streaming reverse proxies.
func Register(r *routing.Router, srv *cpweb.Server) {
	if srv == nil {
		return
	}

	// Loopback-only LLM and read-only MCP provider gateway for Execution Plane cells.
	r.Handle("/gw/{path...}", http.HandlerFunc(srv.ServeGateway))

	// Signed webhooks (GitHub, GitLab/GitVerse, agnostic operational signals, payment gateways).
	r.Handle("/_cp/hooks/{path...}", http.HandlerFunc(srv.ServeWebhook))

	// Authenticated Control Plane REST APIs.
	r.Handle("/_cp/api/forge/{path...}", http.HandlerFunc(srv.ServeForgeAPI))
	r.Handle("/_cp/api/delivery/{path...}", http.HandlerFunc(srv.ServeDeliveryAPI))
	r.Handle("/_cp/api/signals", http.HandlerFunc(srv.ServeSignalsAPI))
	r.Handle("/_cp/api/signals/{path...}", http.HandlerFunc(srv.ServeSignalsAPI))
	r.Handle("/_cp/api/context/providers", http.HandlerFunc(srv.ServeContextProvidersAPI))
	r.Handle("/_cp/api/context/providers/{path...}", http.HandlerFunc(srv.ServeContextProvidersAPI))

	// Published static sites.
	r.Handle("/p/{path...}", http.HandlerFunc(srv.ServePublished))

	// Control Plane account UI, OIDC flows, legal pages, and /_cp/healthz.
	r.Handle("/_cp", http.HandlerFunc(srv.ServeUI))
	r.Handle("/_cp/{path...}", http.HandlerFunc(srv.ServeUI))

	// Everything else proxies to the authenticated workspace's factory-server cell (/v1/*).
	r.Fallback(web.WrapHandler(http.HandlerFunc(srv.ServeProxy)))
}
