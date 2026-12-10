package mac

const sharedWorkerSlots = 4
const sharedWorkerSlotResult = "DAGGER_MAC_SLOT="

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
