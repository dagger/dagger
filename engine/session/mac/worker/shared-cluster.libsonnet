local base = import 'cluster.libsonnet';
local root = std.extVar('DAGGER_MAC_SHARED_WORKER');
local admin = std.extVar('PWD');
local state = std.extVar('MAC_STATE');
local slots = std.parseInt(std.extVar('DAGGER_MAC_SHARED_SLOTS'));
local build = base.worker.buildDirectories[0];
{
  storage: base.storage,
  scheduler: base.scheduler + {
    buildQueueStateGrpcServers: [{ listenPaths: [admin + '/control'], authenticationPolicy: { allow: {} } }],
  },
  worker: base.worker + {
    buildDirectories: [
      local name = std.toString(slot);
      local path = root + '/' + name;
      build + {
        native+: { buildDirectoryPath: path + '/build', cacheDirectoryPath: path + '/cache' },
        runners: [build.runners[0] + {
          endpoint: { address: 'unix:' + path + '/ctl/gate' },
          platform: { properties: [
            { name: 'dagger.mac.slot', value: name },
            { name: 'dagger.mac.state', value: state },
          ] },
          workerId: { slot: name },
        }],
      }
      for slot in std.range(0, slots - 1)
    ],
  },
}
