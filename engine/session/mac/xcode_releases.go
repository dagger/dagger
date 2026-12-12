package mac

type xcodeRelease struct {
	build    string
	archives map[string]string
}

// managedXcodeReleases lists stable Apple archive names and SHA-1 checksums
// from https://xcodereleases.com/data.json. The checksums identify the release.
// The VM uses xip and codesign to verify Apple's signature.
var managedXcodeReleases = map[string]xcodeRelease{
	"16.0": {
		build: "16A242d",
		archives: map[string]string{
			"Xcode_16.xip": "71b15ff10826474491ebca3d36a6ca5964b9e1c5",
		},
	},
	"16.1": {
		build: "16B40",
		archives: map[string]string{
			"Xcode_16.1.xip": "826ec65f2a9a257fcd6c159a9112d8c7ca281759",
		},
	},
	"16.2": {
		build: "16C5032a",
		archives: map[string]string{
			"Xcode_16.2.xip": "aa1a3f12d4217ab04ea4064f40e92399192e15f9",
		},
	},
	"16.3": {
		build: "16E140",
		archives: map[string]string{
			"Xcode_16.3.xip": "ee92d71375179404898215488da6572fbc8e892c",
		},
	},
	"16.4": {
		build: "16F6",
		archives: map[string]string{
			"Xcode_16.4.xip": "a4bdd0259a4b286011b7092b9345507a41831e2d",
		},
	},
	"26.0": {
		build: "17A324",
		archives: map[string]string{
			"Xcode_26_Apple_silicon.xip": "6ff54e55537cc50c89cdc84085e4a4d151b58e9f",
			"Xcode_26_Universal.xip":     "1a45bc64cecd134b46adaf5ee1ed577bd2e901c2",
		},
	},
	"26.0.1": {
		build: "17A400",
		archives: map[string]string{
			"Xcode_26.0.1_Apple_silicon.xip": "dd646dd0db083333e3d21048ef4ad3227f8fd584",
			"Xcode_26.0.1_Universal.xip":     "906a700ec3c7157590d4aead34844c1703f54e50",
		},
	},
	"26.1": {
		build: "17B55",
		archives: map[string]string{
			"Xcode_26.1_Apple_silicon.xip": "7ec74a99fb609ad4267296424190583decf52815",
			"Xcode_26.1_Universal.xip":     "24df34c049bf695f2ef7262815828c52ed5479fe",
		},
	},
	"26.1.1": {
		build: "17B100",
		archives: map[string]string{
			"Xcode_26.1.1_Apple_silicon.xip": "96cb10e34bde5e26f5181e4a89ce2e955b38cd66",
			"Xcode_26.1.1_Universal.xip":     "0a9744fab1e8c590701571902d69a2e97d627ac4",
		},
	},
	"26.2": {
		build: "17C52",
		archives: map[string]string{
			"Xcode_26.2_Apple_silicon.xip": "cdd9d759ab081b08a119f1c49dbc25cd003fa07c",
			"Xcode_26.2_Universal.xip":     "d674471190edb578591b9bc00f10bdeba5752960",
		},
	},
	"26.3": {
		build: "17C529",
		archives: map[string]string{
			"Xcode_26.3_Apple_silicon.xip": "57df9f022c976c991de2404ae674e1e5b3b5d7e2",
			"Xcode_26.3_Universal.xip":     "cebf05ec2920111830af5e08a45f07961e36bfd6",
		},
	},
	"26.4": {
		build: "17E192",
		archives: map[string]string{
			"Xcode_26.4_Apple_silicon.xip": "7f5c126b73f7232d0aee81100beb64678c0af119",
			"Xcode_26.4_Universal.xip":     "daaa962c0f7a42e890cb75743f8b04b4fe1ea1fb",
		},
	},
	"26.4.1": {
		build: "17E202",
		archives: map[string]string{
			"Xcode_26.4.1_Apple_silicon.xip": "0862891593066c47a6f152814d817e84f09e1813",
			"Xcode_26.4.1_Universal.xip":     "863cb396fa28c2f8a820365537bd0b01f0d3e352",
		},
	},
	"26.5": {
		build: "17F42",
		archives: map[string]string{
			"Xcode_26.5_Apple_silicon.xip": "a6d5be1576f29c6cade29c4caea5efa1473c072c",
			"Xcode_26.5_Universal.xip":     "106c0b0f24f828aa9a5224a384df02dcc36c8581",
		},
	},
	"26.6": {
		build: "17F113",
		archives: map[string]string{
			"Xcode_26.6_Apple_silicon.xip": "02ce6fccf6c46c12cbef005fbd48f9eaf7489912",
			"Xcode_26.6_Universal.xip":     "31f49573964bb9b13f1c5f4bad83a23e3be2a44e",
		},
	},
}
