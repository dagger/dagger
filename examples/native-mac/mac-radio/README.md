# Mac Radio

Turn a text bulletin into a radio broadcast. A Mac records it with `say`, encodes the recording with `afconvert`, and puts the offline player on a read-only disk image with `hdiutil`. The local Dang module is in [station/main.dang](station/main.dang).

Use the CLI and engine from this branch. The module uses the first configured Mac that meets the requirements. See the [provider setup](../README.md#configure-a-provider). The guest needs only the built-in macOS tools.

Run these commands from this workspace.

```sh
dagger api call -o out/radio album --script=bulletin.txt --sleeve=./sleeve
open out/radio/index.html
```

Click **Play**. Edit [bulletin.txt](bulletin.txt) and run the command again to hear your own words.

To share the broadcast as a Mac disk image, run this command.

```sh
dagger api call -o out/MacRadio.dmg press --script=bulletin.txt --sleeve=./sleeve
```

To record just the original audio, run this command.

```sh
dagger api call -o out/on-air.aiff on-air --script=bulletin.txt
afplay out/on-air.aiff
```

The script is a Dagger `File`. The player's [sleeve](sleeve) is a Dagger `Directory`. Edit the sleeve and build again to show how Dagger can reuse the recording. To use a configured SSH pool, add its flavor before the function name, for example `dagger api call -o out/on-air.aiff --flavor=demo-pool on-air --script=bulletin.txt`.

## Build the Dagger CLI on a Mac

```sh
dagger api call -o out/dagger build-cli
file out/dagger
./out/dagger version
```

The module checks out a pinned commit from `dagger/dagger`. A Linux container fetches the Go modules for the Darwin build. Dagger downloads the official Go 1.27.4 archive for Apple silicon and checks its SHA-256 digest. The Mac unpacks Go into a temporary directory, compiles `./cmd/dagger`, and runs the new CLI. This works on a guest with no Go installation, Xcode, or internet connection.

Use `--commit=<full-git-sha>` to build another revision that supports Go 1.27.4. Allow time for the first build. Run the same command again to use the cached executable.
