<?php

declare(strict_types=1);

namespace Dagger\Tests\Unit;

use Dagger\Client\AbstractClient;
use Dagger\Container;
use Dagger\GraphQl\QueryBuilderChain;
use Dagger\Service;
use PHPUnit\Framework\Attributes\Group;
use PHPUnit\Framework\TestCase;

#[Group('unit')]
class UpArgumentsTest extends TestCase
{
    public function testPositionalRandomPortDoesNotExposeAllInterfaces(): void
    {
        $client = $this->createMock(AbstractClient::class);
        $client->expects(self::exactly(2))->method('queryLeaf')->willReturnCallback(
            static function ($query): null {
                self::assertStringContainsString('random: true', (string) $query);
                self::assertStringNotContainsString('allInterfaces: true', (string) $query);
                return null;
            }
        );

        (new Container($client, new QueryBuilderChain()))->up(true);
        (new Service($client, new QueryBuilderChain()))->up(null, true);
    }
}
