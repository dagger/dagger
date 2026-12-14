package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sock := core.NativeSocket()
	if len(os.Args) > 1 {
		if os.Args[1] == "" {
			id, err := sock.ID(ctx)
			if err != nil {
				log.Fatal(err)
			}
			if err := json.NewEncoder(os.Stdout).Encode(map[string]core.ID{"Sock": id}); err != nil {
				log.Fatal(err)
			}
			return
		}
		// The entrypoint passes the JSON scalar as a string of JSON text.
		var receiver string
		if err := json.NewDecoder(os.Stdin).Decode(&receiver); err != nil {
			log.Fatal(err)
		}
		var obj struct{ Sock core.ID }
		if err := json.Unmarshal([]byte(receiver), &obj); err != nil {
			log.Fatal(err)
		}
		c, err := dagger.Default(ctx)
		if err != nil {
			log.Fatal(err)
		}
		sock = core.Loaded[*core.Socket](core.NewQuery(c), obj.Sock)
	}
	ln, err := socket.Listen(ctx, sock)
	if err != nil {
		log.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		defer c.Close()
		if _, err := io.WriteString(c, "nested"); err != nil {
			log.Fatal(err)
		}
	}()
	c, err := socket.Dial(ctx, sock)
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	data, err := io.ReadAll(c)
	if err != nil {
		log.Fatal(err)
	}
	if len(os.Args) > 1 {
		fmt.Printf("%q", string(data))
	} else {
		fmt.Print(string(data))
	}
}
