package main

import "net/url"

// databaseLabel is the host, port and database name of a connection string,
// without its user or password, for the start-up log: which database a
// gateway migrates and serves should be visible at a glance.
func databaseLabel(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.Host == "" {
		return "(not a URL)"
	}
	return u.Host + u.Path
}

// listenHost is the address the gateway listens on: HTTP_HOST when it is
// set; otherwise every interface, except in DEV_MODE, where requests are
// trusted by their X-Dev-User header and a gateway reachable from the
// network would let anyone on it act as any user — there it is 127.0.0.1.
// HTTP_HOST=0.0.0.0 opens a dev gateway to the network deliberately.
func listenHost(configured string, devMode bool) string {
	if configured != "" {
		return configured
	}
	if devMode {
		return "127.0.0.1"
	}
	return ""
}
