package io.dagger.client.engineconn;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.CALLS_REAL_METHODS;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.mockStatic;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import com.sun.net.httpserver.HttpServer;
import io.vertx.core.json.JsonObject;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.util.Base64;
import java.util.Optional;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.mockito.MockedStatic;
import uk.org.webcompere.systemstubs.environment.EnvironmentVariables;
import uk.org.webcompere.systemstubs.jupiter.SystemStub;
import uk.org.webcompere.systemstubs.jupiter.SystemStubsExtension;

@ExtendWith(SystemStubsExtension.class)
public class ConnectionTest {

  @SystemStub private EnvironmentVariables environmentVariables;

  @Test
  public void should_return_from_env_connection() throws Exception {
    environmentVariables.set("DAGGER_SESSION_PORT", "52037");
    environmentVariables.set("DAGGER_SESSION_TOKEN", "189de95f-07df-415d-b42a-7851c731359d");
    Optional<Connection> conn = Connection.fromEnv(false);
    assertThat(conn).isPresent();
  }

  @Test
  public void should_send_workspace_options_on_inherited_session() throws Exception {
    HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
    var header = new java.util.concurrent.CompletableFuture<String>();
    server.createContext(
        "/query",
        exchange -> {
          header.complete(exchange.getRequestHeaders().getFirst("X-Dagger-Client-Metadata"));
          byte[] result = "{\"data\":{\"version\":\"test\"}}".getBytes();
          exchange.getResponseHeaders().set("Content-Type", "application/json");
          exchange.sendResponseHeaders(200, result.length);
          exchange.getResponseBody().write(result);
          exchange.close();
        });
    server.start();
    environmentVariables.set(
        "DAGGER_SESSION_PORT", Integer.toString(server.getAddress().getPort()));
    environmentVariables.set("DAGGER_SESSION_TOKEN", "secret");
    Connection conn = Connection.get(".", true);
    try {
      conn.getGraphQLClient().executeSync("{version}");
      JsonObject metadata = new JsonObject(new String(Base64.getDecoder().decode(header.get())));
      assertThat(metadata.getString("client_id")).isNotEmpty();
      assertThat(metadata.getString("client_version")).isEqualTo(Provisioning.getCLIVersion());
      assertThat(metadata.getBoolean("load_workspace_modules")).isTrue();
    } finally {
      conn.close();
      server.stop(0);
    }
  }

  @Test
  public void should_return_empty_connection_when_env_not_set() throws Exception {
    Optional<Connection> conn;

    environmentVariables.set("DAGGER_SESSION_PORT", null);
    environmentVariables.set("DAGGER_SESSION_TOKEN", null);
    conn = Connection.fromEnv(false);
    assertThat(conn).isEmpty();

    environmentVariables.set("DAGGER_SESSION_PORT", "52037");
    environmentVariables.set("DAGGER_SESSION_TOKEN", null);
    conn = Connection.fromEnv(false);
    assertThat(conn).isEmpty();

    environmentVariables.set("DAGGER_SESSION_PORT", null);
    environmentVariables.set("DAGGER_SESSION_TOKEN", "189de95f-07df-415d-b42a-7851c731359d");
    conn = Connection.fromEnv(false);
    assertThat(conn).isEmpty();
  }

  @Test
  public void should_return_connection_from_dynamic_provisioning() throws Exception {
    CLIRunner runner = mock(CLIRunner.class);
    when(runner.getConnectionParams())
        .thenReturn(new ConnectParams(57535, "6fb6d80b-5e7a-42f7-913c-31a6e50c140d"));
    Connection conn = Connection.fromCLI(runner);
    verify(runner, times(1)).getConnectionParams();
    conn.close();
    verify(runner, times(1)).shutdown();
  }

  @Test
  public void should_not_call_dynamic_provisioning_when_env_vars_are_present() throws Exception {
    MockedStatic<Connection> connectionMockedStatic =
        mockStatic(Connection.class, CALLS_REAL_METHODS);
    environmentVariables.set("DAGGER_SESSION_PORT", "52037");
    environmentVariables.set("DAGGER_SESSION_TOKEN", "189de95f-07df-415d-b42a-7851c731359d");
    Connection conn = Connection.get("/tmp");
    assertThat(conn).isNotNull();
    connectionMockedStatic.verify(() -> Connection.fromCLI(any()), never());
  }

  @Test
  public void should_fail_when_download_fails() throws Exception {
    environmentVariables.set("_EXPERIMENTAL_DAGGER_CLI_BIN", null);
    CLIDownloader downloader = mock(CLIDownloader.class);
    when(downloader.downloadCLI()).thenThrow(new IOException("DOWNLOAD FAILED"));
    CLIRunner runner = new CLIRunner(".", false, downloader);
    assertThatThrownBy(() -> Connection.fromCLI(runner))
        .isInstanceOf(IOException.class)
        .hasMessage("DOWNLOAD FAILED");
  }

  @Test
  public void should_fail_when_clirunner_fails() throws Exception {
    CLIRunner runner = mock(CLIRunner.class);
    when(runner.getConnectionParams()).thenThrow(new IOException("FAILED"));
    assertThatThrownBy(() -> Connection.fromCLI(runner))
        .isInstanceOf(IOException.class)
        .hasMessage("FAILED");
  }
}
