"""Serve credentials through a Dagger socket listener."""

from __future__ import annotations

from contextlib import asynccontextmanager
from typing import TYPE_CHECKING

from dagger.client.gen import SocketListener

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Awaitable, Callable


@asynccontextmanager
async def serve(
    listener: SocketListener,
    lookup: Callable[[str, str, bool], Awaitable[tuple[str, str]]],
) -> AsyncIterator[None]:
    """Register a provider for this context.

    The callback receives the registry host, repository and push flag.
    Check the destination before returning a username and password.
    Raise an exception to deny access.
    """
    if not isinstance(listener, SocketListener):
        msg = "Expected a SocketListener"
        raise TypeError(msg)
    key = await listener.id()
    session = listener._ctx.conn.session  # noqa: SLF001
    async with await session.reverse_server.listen(session, key, "registry", lookup):
        yield
