package artifact

import "slices"

// workspaceSDKMatrices are the matrices of the workspace's SDKs. The engine
// builds their rows from the [sdks.*] configuration and walks no module for
// them, and a module's collection of WorkspaceSDK items contributes only the
// items, so no module supplies them.
var workspaceSDKMatrices = []string{"WorkspaceSDK.generate", "WorkspaceSDK.generate.stale"}

// IsWorkspaceSDKMatrix reports whether a matrix, as an address spells it after
// the #, is one of the workspace SDKs'.
func IsWorkspaceSDKMatrix(matrix string) bool {
	return slices.Contains(workspaceSDKMatrices, matrix)
}
