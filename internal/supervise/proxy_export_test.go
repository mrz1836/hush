package supervise

import "net/http"

// ProxyHandler exposes the proxy's request handler so tests can set a
// RemoteAddr that a loopback listener can never produce.
func ProxyHandler(p *Proxy) http.Handler { return p.handler() }
