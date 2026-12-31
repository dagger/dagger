package main

import (
	"context"
	"strings"

	"dagger/cli-dev/internal/dagger"
	"dagger/cli-dev/internal/dagger/clients/alpine"
)

type cliS3UploadSet struct {
	Dir   string
	Files []string
}

// cliS3UploadSets are the files that a release of tag at commit uploads, by
// their directory in the bucket. Each set goes out after the one before it: an
// installer of main's head looks up its commit in the head's checksums.txt, and
// downloads that commit's files, so those must be there first.
func cliS3UploadSets(tag, commit string) []cliS3UploadSet {
	if cliReleaseModeForTag(tag) == cliReleaseModeMain {
		return []cliS3UploadSet{
			{
				Dir:   "dagger/main/" + commit,
				Files: append(cliReleaseArchiveNames(commit), "checksums.txt"),
			},
			{
				Dir:   "dagger/main/head",
				Files: append(cliReleaseArchiveNames("head"), "checksums.txt"),
			},
		}
	}
	return []cliS3UploadSet{{
		Dir:   "dagger/releases/" + strings.TrimPrefix(tag, "v"),
		Files: append(cliReleaseArchiveNames(tag), "checksums.txt"),
	}}
}

func (cli *CliDev) publishReleaseArtifactsToS3(
	ctx context.Context,
	dist *dagger.Directory,
	tag string,
	commit string,
	awsAccessKeyID *dagger.Secret,
	awsSecretAccessKey *dagger.Secret,
	awsRegion string,
	awsBucket string,
	awsEndpointURL string,
) error {
	var manifest strings.Builder
	for _, set := range cliS3UploadSets(tag, commit) {
		for _, file := range set.Files {
			manifest.WriteString(set.Dir)
			manifest.WriteByte('\t')
			manifest.WriteString(file)
			manifest.WriteByte('\n')
		}
	}

	ctr := alpine.
		New(alpine.AlpineOpts{
			Branch:   "3.22",
			Packages: []string{"aws-cli"},
		}).
		Container().
		WithMountedDirectory("/dist", dist).
		WithNewFile("/upload-manifest", manifest.String()).
		With(optSecretVariable("AWS_ACCESS_KEY_ID", awsAccessKeyID)).
		With(optSecretVariable("AWS_SECRET_ACCESS_KEY", awsSecretAccessKey)).
		WithEnvVariable("AWS_REGION", awsRegion).
		WithEnvVariable("AWS_BUCKET", awsBucket).
		With(optEnvVariable("AWS_ENDPOINT_URL", awsEndpointURL)).
		WithEnvVariable("AWS_EC2_METADATA_DISABLED", "true").
		WithExec([]string{"sh", "-ec", s3UploadScript})

	_, err := ctr.Sync(ctx)
	return err
}

const s3UploadScript = `set -eu
	while IFS='	' read -r dir file; do
		[ -n "$dir" ] || continue
		aws_args=""
		if [ -n "${AWS_ENDPOINT_URL:-}" ]; then
			aws_args="--endpoint-url $AWS_ENDPOINT_URL"
		fi
		case "$file" in
			*.tar.gz)
				content_type="application/x-gzip"
				;;
			*.zip)
				content_type="application/zip"
				;;
			checksums.txt)
				content_type="text/plain; charset=utf-8"
				;;
			*)
				echo "unknown release artifact type: $file" >&2
				exit 1
				;;
		esac
		# shellcheck disable=SC2086
		aws $aws_args s3 cp "/dist/$file" "s3://$AWS_BUCKET/$dir/$file" \
			--content-disposition "attachment;filename=$file" \
			--content-type "$content_type" \
			--no-guess-mime-type
	done < /upload-manifest
	`
