package dagql

import (
	"fmt"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/opencontainers/go-digest"
)

// A union into a class that many terms take as an input, on a local
// engine's cache: a new result whose content another result already has
// joins its class to that one, which uses calls take as their receiver.
func BenchmarkUnionIntoAUsedClass(b *testing.B) {
	for _, uses := range []int{100, 10_000} {
		b.Run(fmt.Sprintf("uses=%d", uses), func(b *testing.B) {
			f := &cacheDerivedIndexFixture{setupSession: "union-into-used"}
			f.cache, f.ctx = newCacheDerivedIndexFixtureCache(b, f.setupSession, "")
			defer f.close(b)
			content := call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: digest.FromString("union-into-used-content")}
			base := cacheDerivedIndexPublishPersistedResult(b, f, cacheTestIntCall("base-request"), cacheTestIntCall("base-response", content), 0)
			for i := range uses {
				use := cacheDerivedIndexPublishPersistedResult(b, f, cacheTestIntCall(fmt.Sprint("use-request-", i)), cacheTestIntCall(fmt.Sprint("use-response-", i)), i)
				structural := &ResultCall{
					Kind:     ResultCallKindField,
					Type:     NewResultCallType(Int(0).Type()),
					Field:    fmt.Sprint("use-", i),
					Receiver: &ResultCallRef{ResultID: uint64(base.cacheSharedResult().id)},
				}
				if err := f.cache.TeachCallEquivalentToResult(f.ctx, f.setupSession, structural, use); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				i++
				twin := fmt.Sprint("twin-", i)
				cacheDerivedIndexPublishPersistedResult(b, f, cacheTestIntCall(twin+"-request"), cacheTestIntCall(twin+"-response", content), uses+i)
			}
		})
	}
}
