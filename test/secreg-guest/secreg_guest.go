// Guest side helper for the security regression tests, run inside a container.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
)

func main() {
	if len(os.Args) != 3 || os.Args[1] != "big-patch" {
		fmt.Println("usage: secreg-guest big-patch <bytes>")
		os.Exit(1)
	}

	size, err := strconv.Atoi(os.Args[2])
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	client := http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", "/dev/incus/sock")
			},
		},
	}

	// A state update carrying a value of the requested size.
	body := append([]byte(`{"state":"`), bytes.Repeat([]byte("a"), size)...)
	body = append(body, []byte(`"}`)...)

	req, err := http.NewRequest(http.MethodPatch, "http://unix/1.0", bytes.NewReader(body))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	resp, err := client.Do(req)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	defer func() { _ = resp.Body.Close() }()

	n, _ := io.Copy(io.Discard, resp.Body)
	fmt.Printf("status=%d size=%d\n", resp.StatusCode, n)
}
