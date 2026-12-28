// Command tupley-reader is the Lambda function behind the step viewer. It runs
// on provided.al2023 as "bootstrap" and is invoked by the Tupley Cloud API only.
package main

import (
	"context"
	"log"
	"os"
	"runtime/debug"
	"strconv"

	"github.com/tupleyai/tupley-cli/internal/reader"
)

func main() {
	l := log.New(os.Stderr, "", 0)
	host := os.Getenv("AWS_LAMBDA_RUNTIME_API")
	if host == "" {
		l.Fatal("tupley-reader runs in AWS Lambda; AWS_LAMBDA_RUNTIME_API is not set")
	}
	if mb, err := strconv.ParseInt(os.Getenv("AWS_LAMBDA_FUNCTION_MEMORY_SIZE"), 10, 64); err == nil {
		debug.SetMemoryLimit(mb << 20 * 4 / 5)
	}
	s, err := reader.New("/tmp/tupley-reader", l)
	if err != nil {
		l.Fatal(err)
	}
	l.Fatal(reader.Serve(context.Background(), host, l, s.Handle))
}
