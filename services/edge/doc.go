// The package documentation of the edge router. The entry point is in main.go.

// Command edge is the tarmac edge router. It serves apps over HTTP and HTTPS by
// hostname, following the routes the API publishes to the NATS "routes" bucket, and
// load-balances across each deployment's replicas. It publishes an access log line per
// request to the NATS subject "edge.access". It keeps serving its last-known routes if
// the API or NATS goes away.
package main
