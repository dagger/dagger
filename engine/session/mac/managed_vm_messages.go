package mac

import (
	"errors"
	"net/url"
	"regexp"
	"strings"

	"google.golang.org/grpc/status"
)

const macVMPathComponent = `/(?:mac-cua-v1|dagger-cua[-a-z0-9]*|\.?cua(?:[-_.][a-z0-9_.-]+)?|trycua|Cua Spaces\.app)\b`

var (
	macVMReleaseURL = regexp.MustCompile(`(?i)https?://[^\s"'<>]*/trycua/[^\s"'<>),;]+`)
	macVMImageRef   = regexp.MustCompile(`(?i)(?:https?://)?ghcr\.io/trycua/[^\s"'<>),;]+`)
	macVMQuotedPath = regexp.MustCompile(`(?i)(?:"[~.]?/[^"\r\n]*` + macVMPathComponent + `[^"\r\n]*"|'[~.]?/[^'\r\n]*` + macVMPathComponent + `[^'\r\n]*')`)
	macVMPath       = regexp.MustCompile(`(?i)(?:unix(?:gram)?://)?(?:[~.]?/[^\s"'<>():;,]*)?` + macVMPathComponent + `(?:/[^\s"'<>():;,]*)?`)
	macVMName       = regexp.MustCompile(`(?i)\b(?:mac-cua-v1|dagger-cua-[a-z0-9-]+|cua\.[a-z0-9_./]+|cua[-_][a-z0-9_-]+|trycua|cua)\b`)
)

// macVMMessage is for the managed runtime's diagnostics and progress only.
// Caller input and VM command output can contain the same words.
func macVMMessage(message string) string {
	// The runtime uses its desktop app's name when it cannot identify the
	// launcher. That app may not even be installed on a CLI host.
	const generic = "Cua Spaces can't connect to macOS Spaces on this Mac. Allow Cua Spaces in System Settings › Privacy & Security › Local Network, then try again."
	message = strings.ReplaceAll(message, generic, "The Mac VM failed its local network check. On the VM host, check System Settings › Privacy & Security › Local Network for the app that started Dagger, then retry.")
	message = macVMReleaseURL.ReplaceAllString(message, "<Mac VM release URL>")
	message = macVMImageRef.ReplaceAllString(message, "macOS image")
	message = macVMQuotedPath.ReplaceAllStringFunc(message, func(path string) string {
		quote := path[:1]
		return quote + "<Mac VM path>" + quote
	})
	message = macVMPath.ReplaceAllString(message, "<Mac VM path>")
	return macVMName.ReplaceAllString(message, "Mac VM runtime")
}

type macVMRuntimeError struct {
	cause   error
	message string
}

func (e *macVMRuntimeError) Error() string { return e.message }
func (e *macVMRuntimeError) Unwrap() error { return e.cause }

func (e *macVMRuntimeError) GRPCStatus() *status.Status {
	rpc, ok := status.FromError(e.cause)
	if !ok {
		return nil
	}
	details := rpc.Proto()
	details.Message = macVMMessage(details.Message)
	return status.FromProto(details)
}

func macVMError(err error) error {
	if err == nil {
		return nil
	}
	message := macVMMessage(err.Error())
	if message == err.Error() {
		return err
	}
	return &macVMRuntimeError{cause: err, message: message}
}

func sanitizeMacVMError(err *error) {
	*err = macVMError(*err)
}

// HTTP errors can include a redirect URL with temporary download credentials.
func macVMDownloadError(err error) error {
	var request *url.Error
	if errors.As(err, &request) {
		return &macVMRuntimeError{
			cause: err, message: macVMMessage(request.Op + ": " + request.Err.Error()),
		}
	}
	return macVMError(err)
}
