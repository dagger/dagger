// A module with a service made of endpoints, used to test that dagger start
// forwards its TCP endpoints and skips its IP endpoints.
package main

import (
	"dagger/endpoints-start/internal/dagger"
)

type EndpointsStart struct{}

func web(body string) *dagger.Service {
	return dag.Container().
		From("busybox:1.37.0").
		WithNewFile("/www/index.html", body).
		WithExposedPort(8080).
		WithDefaultArgs([]string{"httpd", "-f", "-p", "8080", "-h", "/www"}).
		AsService()
}

// A web endpoint, and an endpoint at the IP level
// +up
func (m *EndpointsStart) App() *dagger.Service {
	return dag.Service().
		WithEndpoint("web", web("endpoint-web").EndpointByName("tcp-8080").WithAppProtocol("http")).
		WithEndpoint("raw", web("endpoint-raw").EndpointByName("tcp-8080").WithForwardLevel(dagger.ForwardLevelIp))
}
