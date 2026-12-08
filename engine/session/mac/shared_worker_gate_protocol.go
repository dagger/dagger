package mac

const sharedWorkerSlots = 4

type sharedWorkerControl struct {
	Action string
	ID     string
}

type sharedWorkerControlResult struct {
	Slot  string
	Error string
}
