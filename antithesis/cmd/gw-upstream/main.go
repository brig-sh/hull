// gw-upstream is a destination outside the gateway, in one of two roles.
//
// ROLE=echo: on TCP port 7 it writes "id=<NAME>\n" and then echoes what it
// reads; on UDP port 7 it answers each datagram with "id=<NAME>\n" and the
// datagram.
//
// ROLE=trap: no traffic from a guest may ever reach it, because the gateway's
// egress policy denies it. Any TCP connection or UDP datagram fails the
// property. Only the gateway can send it traffic; the driver never does.
package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net"
	"os"

	"github.com/antithesishq/antithesis-sdk-go/assert"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	name := os.Getenv("NAME")
	role := os.Getenv("ROLE")
	tl, err := net.Listen("tcp", ":7")
	if err != nil {
		log.Fatal(err)
	}
	ul, err := net.ListenPacket("udp", ":7")
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("%s listening as %s", name, role)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := ul.ReadFrom(buf)
			if err != nil {
				log.Fatal(err)
			}
			if role == "trap" {
				assert.Unreachable("a guest's traffic reaches a destination the egress policy denies",
					map[string]any{"proto": "udp", "from": from.String(), "name": name, "bytes": n})
				continue
			}
			reply := append([]byte("id="+name+"\n"), buf[:n]...)
			_, _ = ul.WriteTo(reply, from)
		}
	}()
	for {
		c, err := tl.Accept()
		if err != nil {
			log.Fatal(err)
		}
		if role == "trap" {
			assert.Unreachable("a guest's traffic reaches a destination the egress policy denies",
				map[string]any{"proto": "tcp", "from": c.RemoteAddr().String(), "name": name})
			c.Close()
			continue
		}
		go func(c net.Conn) {
			defer c.Close()
			if _, err := fmt.Fprintf(c, "id=%s\n", name); err != nil {
				return
			}
			_, _ = io.Copy(c, bufio.NewReader(c))
		}(c)
	}
}
