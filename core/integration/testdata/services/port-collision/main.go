// A module with two services that expose the same port, used to test that
// dagger start gives the second one a random port.
package main

import (
	"dagger/port-collision/internal/dagger"
)

type PortCollision struct{}

func web(body string) *dagger.Service {
	return dag.Container().
		From("busybox:1.37.0").
		WithNewFile("/www/index.html", body).
		WithExposedPort(8080).
		WithDefaultArgs([]string{"httpd", "-f", "-p", "8080", "-h", "/www"}).
		AsService()
}

// First web server on port 8080
// +up
func (m *PortCollision) Web() *dagger.Service {
	return web("first")
}

// Second web server also on port 8080
// +up
func (m *PortCollision) WebDuplicate() *dagger.Service {
	return web("second")
}
