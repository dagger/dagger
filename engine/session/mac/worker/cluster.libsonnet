// One scheduler, worker and runner per lease. All sockets are inside a
// private directory on the Mac. The client forwards only the REAPI socket.
local root = std.extVar('PWD');
local socket(name) = { address: 'unix:' + root + '/' + name };
local listen(name) = [{ listenPaths: [root + '/' + name], authenticationPolicy: { allow: {} } }];
local access = { getAuthorizer: { allow: {} }, putAuthorizer: { allow: {} } };
// A source tree can publish tens of thousands of blobs in one action.
// Keep their lookup keys resident until the engine has read the outputs.
local disk(name, size, keyMiB = 1) = { 'local': {
  keyLocationMap: { onBlockDevice: { file: { path: name + '.keys', sizeBytes: keyMiB * 1024 * 1024 } },
                    maximumGetAttempts: 16, maximumPutAttempts: 64 },
  oldBlocks: 4, currentBlocks: 8, newBlocks: 1,
  blocksOnBlockDevice: { source: { file: { path: name + '.blocks', sizeBytes: size } }, spareBlocks: 2 },
} };
local backend = { grpc: { client: socket('api') } };
local cas(chunks, mappings) = { chunkStorage: chunks, chunkMappingStorage: mappings };
local remoteCAS = cas(backend, backend);
local common = { global: {}, maximumMessageSizeBytes: 4194304 };
local platform = { properties: [{ name: 'dagger.mac.state', value: std.extVar('MAC_STATE') }] };
{
  storage: common + {
    grpcServers: listen('api'),
    supportedCompressors: ['ZSTD'],
    schedulers: { '': { endpoint: socket('execute') } },
    executeAuthorizer: { allow: {} },
    contentAddressableStorageServer: access + {
      contentAddressableStorage: cas(disk('cas', std.parseInt(std.extVar('DAGGER_MAC_CAS_MIB')) * 1024 * 1024, 32) + { 'local'+: { chunkingParameters: { minChunkSizeBytes: 262144, horizonSizeBytes: 2097152 } } }, disk('mapping', 16 * 1024 * 1024)),
      maximumChunkCount: 100000, findMissingAuthorizer: { allow: {} },
    },
    actionCache: access + { backend: disk('actions', 16 * 1024 * 1024) },
    fileSystemAccessCache: access + { backend: disk('access', 16 * 1024 * 1024) },
  },
  scheduler: common + {
    clientGrpcServers: listen('execute'), workerGrpcServers: listen('queue'),
    contentAddressableStorage: remoteCAS,
    modifyDrainsAuthorizer: { deny: {} }, killOperationsAuthorizer: { deny: {} },
    executeAuthorizer: { allow: {} }, synchronizeAuthorizer: { allow: {} },
    actionRouter: { simple: {
      platformKeyExtractor: { action: {} },
      initialSizeClassAnalyzer: { defaultExecutionTimeout: '1800s', maximumExecutionTimeout: '7200s' },
    } },
    platformQueueWithNoWorkersTimeout: '30s',
  },
  worker: common + {
    scheduler: socket('queue'),
    blobstore: { actionCache: backend, contentAddressableStorage: remoteCAS },
    buildDirectories: [{
      native: { buildDirectoryPath: root + '/build', cacheDirectoryPath: root + '/cache',
                maximumCacheFileCount: 65536, maximumCacheSizeBytes: 1073741824, cacheReplacementPolicy: 'LEAST_RECENTLY_USED' },
      runners: [{ endpoint: socket('runner'), concurrency: 1, platform: platform,
                  maximumFilePoolFileCount: 10000, maximumFilePoolSizeBytes: 1073741824 }],
    }],
    inputDownloadConcurrency: 8, outputUploadConcurrency: 8,
    filePool: { blockDevice: { file: { path: 'pool', sizeBytes: 1073741824 } } },
    directoryCache: { maximumCount: 1000, maximumSizeBytes: 8 * 1024 * 1024, cacheReplacementPolicy: 'LEAST_RECENTLY_USED' },
  },
  runner: { global: {}, grpcServers: listen('runner'), buildDirectoryPath: root + '/build', setTmpdirEnvironmentVariable: true },
}
