package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/charmbracelet/huh"
	"github.com/dagger/dagger/dagql/idtui"
)

var xcodePromptMu sync.Mutex

func confirmXcodeLicense(ctx context.Context, version string) (bool, error) {
	// Queue prompts for different versions without serializing their downloads.
	xcodePromptMu.Lock()
	defer xcodePromptMu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// A background terminal session suspends the frontend and may be waiting on this request.
	if !terminalMu.TryLock() {
		return false, errors.New("the terminal is in use")
	}
	defer terminalMu.Unlock()

	var accepted bool
	form := idtui.NewForm(huh.NewGroup(
		idtui.NewExplicitConfirm("Accept", "Decline", &accepted).
			Title(fmt.Sprintf("Accept the Xcode %s license?", version)).
			TitleLink("https://www.apple.com/legal/sla/docs/xcode.pdf").
			Description("Read the license at https://www.apple.com/legal/sla/docs/xcode.pdf\n" +
				"If you accept, Dagger records your acceptance in its virtual machines.\n" +
				"If Xcode is missing from ~/Downloads, Dagger opens Apple Developer.\n" +
				"1. Sign in and find Xcode " + version + " with the hammer icon.\n" +
				"2. Select View Details. Save the .xip file in Downloads.\n" +
				"3. Leave the file unopened. Dagger continues automatically."),
	))
	if err := Frontend.HandleForm(ctx, form); err != nil {
		return false, err
	}
	return accepted, nil
}
