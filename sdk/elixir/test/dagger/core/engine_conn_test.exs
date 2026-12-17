defmodule Dagger.Core.EngineConnTest do
  use ExUnit.Case, async: false

  alias Dagger.Core.EngineConn

  test "only a client that requests workspace modules sends metadata" do
    for {key, value} <- [{"DAGGER_SESSION_PORT", "1234"}, {"DAGGER_SESSION_TOKEN", "secret"}] do
      old = System.get_env(key)
      on_exit(fn -> if old, do: System.put_env(key, old), else: System.delete_env(key) end)
      System.put_env(key, value)
    end

    assert {:ok, %{headers: []}} = EngineConn.get([])
    assert {:ok, conn} = EngineConn.get(load_workspace_modules: true)
    assert [{"x-dagger-client-metadata", header}] = conn.headers
    metadata = header |> Base.decode64!() |> Jason.decode!()
    assert metadata["client_version"] == Dagger.Core.Version.engine_version()
    assert metadata["client_id"]
    assert metadata["load_workspace_modules"]
  end
end
