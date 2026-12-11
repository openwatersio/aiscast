//go:build nonetwork

package main

// peers is empty in a test build, so it never mints a token at a real peer or publishes there.
var peers []peer
