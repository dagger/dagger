package main

import "github.com/dagger/dagger/engine/distconsts"

const (
	engineServerPath      = "/usr/local/bin/dagger-engine"
	daggerInitPath        = distconsts.DaggerInitPath
	daggerInitSessionPath = distconsts.DaggerInitSessionPath
	daggerCLIPath         = distconsts.DaggerCLIPath
	tiniPath              = distconsts.TiniPath
	gitRemoteEntirePath   = "/usr/local/bin/git-remote-entire"
)

const (
	golangVersion = distconsts.GolangVersion
	golangImage   = distconsts.GolangImage

	alpineImage = distconsts.AlpineImage

	cniVersion    = "v1.9.0"
	cniChecksum   = "sha256:5091841a4f379ab6159152b546efc4523d55694c8adc4f19cc7c68f9d1db6d75"
	sshfsVersion  = "3.7.6"
	sshfsChecksum = "sha256:6a1bcb31450a077e9cb1b7ff158c71de34db697c3c0da6cb362502131e495893"

	tiniVersion = "v0.19.0"

	// dagger/golangci-lint commit whose export driver the Go SDK's codegen
	// loads a module's imports through, from dagger/go's archives.
	golangciLintCommit   = "124019e8bb1fdc33a818759ba78e32ab429e28d5"
	golangciLintChecksum = "sha256:c2c2b608f0adb8cf992e2ad7ba25ba486ff9a7ebff4612b014f705b395b97897"

	entireCLIVersion = "0.12.2"
)

var tiniChecksums = map[string]string{
	"amd64": "sha256:93dcc18adc78c65a028a84799ecf8ad40c936fdfc5f2a57b1acda5a8117fa82c",
	"arm64": "sha256:07952557df20bfd2a95f9bef198b445e006171969499a1d361bd9e6f8e5e0e81",
}

var entireCLIChecksums = map[string]string{
	"amd64": "sha256:bfc5c8d5b599f328775b89b735db020c963e307b6a324fc30ce371fe8fa789e8",
	"arm64": "sha256:f08a1b8c6352d3f78076268dc67b0b273d7f62dbab94b15aec028e7b4257ad0c",
}
