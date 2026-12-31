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
	ctr := alpine.
		New(alpine.AlpineOpts{
			Branch:   "3.22",
			Packages: []string{"aws-cli"},
		}).
		Container().
		WithMountedDirectory("/dist", dist).
		With(optSecretVariable("AWS_ACCESS_KEY_ID", awsAccessKeyID)).
		With(optSecretVariable("AWS_SECRET_ACCESS_KEY", awsSecretAccessKey)).
		WithEnvVariable("AWS_REGION", awsRegion).
		WithEnvVariable("AWS_BUCKET", awsBucket).
		With(optEnvVariable("AWS_ENDPOINT_URL", awsEndpointURL)).
		WithEnvVariable("AWS_EC2_METADATA_DISABLED", "true")
	for _, set := range cliS3UploadSets(tag, commit) {
		ctr = ctr.WithExec(append([]string{"sh", "-ec", s3UploadScript, "upload", set.Dir}, set.Files...))
	}

	_, err := ctr.Sync(ctx)
	return err
}

// s3UploadScript uploads the files named by its other arguments to the
// directory named by its first, all at once. When one fails, it fails once the
// others are done.
const s3UploadScript = `
upload() {
	case "$1" in
		*.tar.gz) content_type="application/x-gzip" ;;
		*.zip) content_type="application/zip" ;;
		checksums.txt) content_type="text/plain; charset=utf-8" ;;
		*)
			echo "unknown release artifact type: $1" >&2
			return 1
			;;
	esac
	aws ${AWS_ENDPOINT_URL:+--endpoint-url "$AWS_ENDPOINT_URL"} \
		s3 cp "/dist/$1" "s3://$AWS_BUCKET/$dir/$1" \
		--content-disposition "attachment;filename=$1" \
		--content-type "$content_type" \
		--no-guess-mime-type
}

dir=$1
shift
uploads=""
for file; do
	upload "$file" &
	uploads="$uploads $!"
done
status=0
for upload in $uploads; do
	wait "$upload" || status=$?
done
exit "$status"
`
