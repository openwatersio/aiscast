//go:build !nonetwork

package main

// peers is the list every node connects to. There is no setting that removes or replaces an entry: a server that
// stays off the network is built with -tags nonetwork, as the browser tests' server is, or runs with INSECURE_NO_AUTH=1.
var peers = []peer{{Name: "openwaters", URL: "wss://ais.openwaters.io/v1/stream"}}
