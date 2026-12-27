package protocol

import (
	"encoding/json"
	"fmt"
)

// An engine's span of a call that returned the entry of another call reports
// the extra digests of its own call as dagger.io/cache.call.extras: a JSON
// array, empty for a call that has none. With the request digest, the self
// digest and the structural inputs that the span has already, it is what the
// remote cache keeps of the call. A span without the attribute gives no call to
// keep, so a call with no extra digest still says [].

// EncodeCallExtras returns the extra digests of a call as a span carries them.
func EncodeCallExtras(extras []ExtraDigest) (string, error) {
	if len(extras) == 0 {
		// A nil slice would be written as null.
		return "[]", nil
	}
	raw, err := json.Marshal(extras)
	if err != nil {
		return "", fmt.Errorf("call extras: %w", err)
	}
	return string(raw), nil
}

// DecodeCallExtras is EncodeCallExtras's inverse.
func DecodeCallExtras(payload string) ([]ExtraDigest, error) {
	var extras []ExtraDigest
	if err := json.Unmarshal([]byte(payload), &extras); err != nil {
		return nil, fmt.Errorf("call extras: %w", err)
	}
	return extras, nil
}
