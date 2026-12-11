package mac

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strconv"
)

const sharedWorkerSlots = 4

type sharedWorkerControl struct {
	Action    string
	ID        string
	Workspace string `json:",omitempty"`
	PublicKey string `json:",omitempty"`
	Retire    bool   `json:",omitempty"`
}

type sharedWorkerControlResult struct {
	Slot  string
	Error string
}

// WaitForSharedMacWorker waits for the worker to register with the scheduler.
func WaitForSharedMacWorker(ctx context.Context, root string) error {
	_, err := callWorkerGate(ctx, filepath.Join(root, "admin", "gate"), sharedWorkerControl{Action: "ready"})
	return err
}

// The VM host uses the same private SSH tunnel for the gate and Buildbarn.
// Only the Buildbarn socket is forwarded to the engine.
func callWorkerGate(ctx context.Context, socket string, request sharedWorkerControl) (string, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return "", err
	}
	var result sharedWorkerControlResult
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&result); err != nil {
		return "", err
	}
	if result.Error != "" {
		return "", errors.New(result.Error)
	}
	if request.Action == "open" {
		slot, err := strconv.Atoi(result.Slot)
		if err != nil || slot < 0 || slot >= sharedWorkerSlots || strconv.Itoa(slot) != result.Slot {
			return "", errors.New("invalid shared Mac runner slot")
		}
	}
	return result.Slot, nil
}
