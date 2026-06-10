package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"

	"github.com/pngdeity/shell-debug-adapter/adapter"
)

func main() {
	port := flag.Int("port", 0, "Listen port (runs as TCP server if specified)")
	flag.Parse()

	ctx := context.Background()

	if *port != 0 {
		// Run as TCP server
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
		if err != nil {
			log.Fatalf("Failed to listen: %v", err)
		}
		defer listener.Close()
		log.Printf("Listening on 127.0.0.1:%d...\n", *port)

		for {
			conn, err := listener.Accept()
			if err != nil {
				log.Printf("Failed to accept connection: %v\n", err)
				continue
			}

			go func(c net.Conn) {
				defer c.Close()
				ad := adapter.NewAdapter(c, c)
				if err := ad.Start(ctx); err != nil {
					log.Printf("Session ended with error: %v\n", err)
				}
			}(conn)
		}
	} else {
		// Run as stdio server
		ad := adapter.NewAdapter(os.Stdin, os.Stdout)
		if err := ad.Start(ctx); err != nil {
			log.Fatalf("Adapter error: %v", err)
		}
	}
}
