<?php

declare(strict_types=1);

namespace Dagger\Tests\Unit;

use Dagger\Artifacts;
use Dagger\Client\AbstractClient;
use Dagger\GraphQl\QueryBuilderChain;
use PHPUnit\Framework\Attributes\Group;
use PHPUnit\Framework\TestCase;

#[Group('unit')]
class ArtifactDimensionQueryTest extends TestCase
{
    public function testDefaultQueriesKeepTheOldShapeAndTrueAddsTheArgument(): void
    {
        $client = $this->getMockBuilder(AbstractClient::class)
            ->disableOriginalConstructor()
            ->onlyMethods(['queryLeaf'])
            ->getMock();
        $queries = [];
        $client->expects(self::exactly(9))->method('queryLeaf')->willReturnCallback(
            static function ($query) use (&$queries): array {
                $queries[] = (string) $query;
                return [];
            }
        );
        $artifacts = new Artifacts($client, new QueryBuilderChain());
        $artifacts->dimensions();
        $artifacts->dimensions(false);
        $artifacts->dimensions(null);
        $artifacts->dimensions(true);

        $artifacts->filterDimensions(['Tests'])->dimensions();
        $artifacts->filterDimensions(['Tests'], false)->dimensions();
        $artifacts->filterDimensions(['Tests'], null)->dimensions();
        $artifacts->filterDimensions(['Tests'], true)->dimensions();
        $artifacts->filterTypes(['Container'], false)->dimensions();
        self::assertSame([
            'query { dimensions }',
            'query { dimensions }',
            'query { dimensions }',
            'query { dimensions(all: true) }',
            'query { filterDimensions(dimensions: ["Tests"]) { dimensions } }',
            'query { filterDimensions(dimensions: ["Tests"]) { dimensions } }',
            'query { filterDimensions(dimensions: ["Tests"]) { dimensions } }',
            'query { filterDimensions(dimensions: ["Tests"] exclude: true) { dimensions } }',
            'query { filterTypes(types: ["Container"] exclude: false) { dimensions } }',
        ], $queries);
    }
}
