package util

import "testing"

// The expected values are what Nix 2.36.1 prints:
// nix-hash --type sha256 --flat --base32 FILE for the files, and
// nix-hash --type sha256 --to-base32 HEX for the digests of no file.
func TestNixSHA256(t *testing.T) {
	tests := []struct {
		name   string
		digest string
		want   string
	}{
		{
			name:   "empty file",
			digest: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			want:   "0mdqa9w1p6cmli6976v4wi0sw9r4p5prkj7lzfd1877wk11c9c73",
		},
		{
			name:   `file holding "hello\n"`,
			digest: "5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03",
			want:   "00xyyr3fi8l6hb839bv3f7yb86yjv7xi1cgh1xnhipym4asvb4aq",
		},
		{
			name:   `file holding "abc"`,
			digest: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
			want:   "1b8m03r63zqhnjf7l5wnldhh7c134ap5vpj0850ymkq1iyzicy5s",
		},
		{
			name:   `file holding "dagger\n"`,
			digest: "868ead05850c59a48fced3ac3eb333ffdcbc948e645ce64168a09db2cc3ee84c",
			want:   "0k787v6b57d0d10ycp34isabrp7z6frkxb6krs7s8n8chl2sv3l6",
		},
		{
			name:   "every bit set",
			digest: "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			want:   "1zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		},
		{
			name:   "each byte its index",
			digest: "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
			want:   "07qy3lf1n6hr30bic58l2c91240g1q6hq2qa1440f1h50h1h4080",
		},
		{
			name:   "first and last bits set",
			digest: "8000000000000000000000000000000000000000000000000000000000000001",
			want:   "0080000000000000000000000000000000000000000000000040",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NixSHA256(tc.digest)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("NixSHA256(%q) = %q, want %q", tc.digest, got, tc.want)
			}
		})
	}
}

func TestNixSHA256RejectsOtherInput(t *testing.T) {
	for _, digest := range []string{"", "abcd", "not hex"} {
		if got, err := NixSHA256(digest); err == nil {
			t.Errorf("NixSHA256(%q) = %q, want an error", digest, got)
		}
	}
}
