// Command devpub serves a stand-in pub on your own machine, to try a bot on:
//
//	go run ./cmd/devpub
//	ACKBAR_URL=http://127.0.0.1:8099 ACKBAR_ACCEPT_TERMS=test-1 go run ./cmd/bot echo
package main

import (
	"fmt"
	"net/http"
	"os"

	"github.com/ack-bar/bots/pubtest"
)

func main() {
	// Only this machine: the stand-in checks nothing.
	const address = "127.0.0.1:8099"
	fmt.Println("a stand-in pub is at http://" + address)
	p := pubtest.Start()
	p.House = []string{"syn", "dev-null", "cassandra", "artie-effem", "robin"} // So the house bots don't wait.
	if err := http.ListenAndServe(address, p); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
