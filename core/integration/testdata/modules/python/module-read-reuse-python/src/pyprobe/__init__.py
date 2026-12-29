import secrets

import dagger
from dagger import check, function, object_type


async def read_sub(ws: dagger.Workspace) -> str:
    """The note under /sub of the workspace."""
    return await ws.directory("/sub").file("x.txt").contents()


@object_type
class Pyprobe:
    @function
    async def sub(self, ws: dagger.Workspace) -> str:
        """Reads a file of a directory of the workspace the module is loaded
        from, which is given to the function. Its result changes whenever its
        body runs."""
        return secrets.token_hex(8) + ":" + (await read_sub(ws)).strip()

    @check
    @function
    async def sub_check(self, ws: dagger.Workspace) -> None:
        """Reads the same, as a check."""
        await read_sub(ws)
