package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
	"github.com/Khan/genqlient/graphql"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if len(os.Args) > 1 && os.Args[1] == "client" {
		if err := client(ctx, len(os.Args) > 2 && os.Args[2] == "direct"); err != nil {
			log.Fatal(err)
		}
		return
	}
	var target *core.SocketListener
	if len(os.Args) == 1 || os.Args[1] == "" {
		var err error
		target, err = core.NewSocketListener(ctx)
		if err != nil {
			log.Fatal(err)
		}
		if len(os.Args) > 1 {
			id, err := target.ID(ctx)
			if err != nil {
				log.Fatal(err)
			}
			if err := json.NewEncoder(os.Stdout).Encode(map[string]core.ID{"Listener": id}); err != nil {
				log.Fatal(err)
			}
			return
		}
	} else {
		// The entrypoint passes the JSON scalar as a string of JSON text.
		var payload string
		if err := json.NewDecoder(os.Stdin).Decode(&payload); err != nil {
			log.Fatal(err)
		}
		var obj struct{ Listener core.ID }
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			log.Fatal(err)
		}
		c, err := dagger.Default(ctx)
		if err != nil {
			log.Fatal(err)
		}
		target = core.Loaded[*core.SocketListener](core.NewQuery(c), obj.Listener)
	}
	ln, err := socket.Listen(ctx, target)
	if err != nil {
		log.Fatal(err)
	}
	defer ln.Close()
	if len(os.Args) > 2 {
		var receiver string
		if err := json.Unmarshal([]byte(os.Args[2]), &receiver); err != nil {
			log.Fatal(err)
		}
		var web struct{ Name string }
		if err := json.Unmarshal([]byte(receiver), &web); err != nil {
			log.Fatal(err)
		}
		// One counter per invocation. Each wget opens a new connection.
		var count atomic.Int32
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s%d", web.Name, count.Add(1))
		}), ReadHeaderTimeout: 10 * time.Second}
		log.Fatal(server.Serve(ln))
	}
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
	c, err := socket.Dial(ctx, target.Socket())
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

func client(ctx context.Context, direct bool) error {
	c, err := dagger.Default(ctx)
	if err != nil {
		return err
	}
	var result struct {
		Tiny struct {
			Web struct{ AsSocket struct{ ID core.ID } }
		}
	}
	err = dagger.ModuleGraphQLClient(c, "/tiny", "").MakeRequest(ctx,
		&graphql.Request{Query: `{tiny{web{... on SocketServer{asSocket{id}}}}}`}, &graphql.Response{Data: &result})
	if err != nil {
		return err
	}
	q := core.NewQuery(c)
	sock := core.Loaded[*core.Socket](q, result.Tiny.Web.AsSocket.ID)
	if direct {
		// A direct dial starts Serve. Keep this connection open while the
		// container binds the same server and opens two more connections.
		conn, err := socket.Dial(ctx, sock)
		if err != nil {
			return err
		}
		defer conn.Close()
		if deadline, ok := ctx.Deadline(); ok {
			if err := conn.SetDeadline(deadline); err != nil {
				return err
			}
		}
		if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: app\r\n\r\n"); err != nil {
			return err
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if _, err := io.Copy(os.Stdout, resp.Body); err != nil {
			return err
		}
	}
	app := q.Service().WithEndpoint("web", sock.AsServiceEndpoint().WithTCPPort(8000))
	// Give each start path a distinct exec cache key. Otherwise a parallel
	// test can supply both replies without contacting this server.
	out, err := q.Container().From("alpine").WithServiceBinding("app", app).
		WithEnvVariable("DIRECT_FIRST", fmt.Sprint(direct)).
		WithExec([]string{"sh", "-ec", "wget -qO- http://app:8000; wget -qO- http://app:8000"}).Stdout(ctx)
	if err != nil {
		return err
	}
	fmt.Print(out)
	return nil
}
