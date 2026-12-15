<?php

namespace Dagger;

use Dagger\Connection\CliDownloader;
use Dagger\Connection\EnvSessionConnection;
use Dagger\Connection\ProcessSessionConnection;
use Dagger\Connection\Provisioning;
use GraphQL\Client;
use InvalidArgumentException;

abstract class Connection
{
    protected ?Client $client;

    public static function get(string $workingDir = '', bool $loadWorkspaceModules = false): Connection
    {
        $connection = static::newEnvSession($loadWorkspaceModules);

        if (!empty($workingDir)) {
            throw new InvalidArgumentException(
                'cannot configure workdir for existing session' .
                ' (please use --workdir or host.directory with absolute paths instead)'
            );
        }

        if (null === $connection) {
            $connection = static::newProcessSession($workingDir, $loadWorkspaceModules, new CliDownloader());
        }

        return $connection;
    }

    public static function newEnvSession(bool $loadWorkspaceModules = false): ?EnvSessionConnection
    {
        $port = getenv('DAGGER_SESSION_PORT');
        $token = getenv('DAGGER_SESSION_TOKEN');

        if (false === $port || false === $token) {
            return null;
        }

        return new EnvSessionConnection($loadWorkspaceModules);
    }

    /**
     * @deprecated
     * dagger modules will always have the environment variables set
     * so we don't need to download a CLI Client
     */
    public static function newProcessSession(
        string $workDir,
        bool $loadWorkspaceModules,
        CliDownloader $cliDownloader
    ): ProcessSessionConnection {
        return new ProcessSessionConnection($workDir, $loadWorkspaceModules, $cliDownloader);
    }

    protected static function createGraphQlClient(
        int $port,
        string $token,
        bool $loadWorkspaceModules = false
    ): Client {
        $encodedToken = base64_encode("{$token}:");
        $headers = [
            'Authorization' => "Basic {$encodedToken}",
        ];

        if ($loadWorkspaceModules) {
            $headers['X-Dagger-Client-Metadata'] = base64_encode(json_encode([
                'client_id' => bin2hex(random_bytes(16)),
                'client_version' => Provisioning::getCliVersion(),
                'load_workspace_modules' => true,
            ], JSON_THROW_ON_ERROR));
        }

        $traceparent = getenv('TRACEPARENT');
        if ($traceparent) {
            $headers = array_merge($headers, ['Traceparent' => $traceparent]);
        }

        return new Client("http://127.0.0.1:{$port}/query", $headers);
    }

    abstract public function connect(): Client;

    abstract public function close(): void;
}
