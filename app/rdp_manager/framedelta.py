"""Rebuilds the remote screen from /frame.delta.

The host sends only what changed since the picture the viewer already has. The
format is described in core/host/delta.go.
"""

import io
import struct

try:
    from PIL import Image
except ImportError:             # the viewer then asks for whole PNG pictures
    Image = None

_HEAD = struct.Struct(">4sQHHHH")
_MOVE = struct.Struct(">6H")
_TILE = struct.Struct(">4HI")


class Picture:
    """The screen as last received, and the tag that names it."""

    def __init__(self):
        self.reset()

    def reset(self):
        """Forget the picture, so the host sends the whole screen next."""
        self._image = None
        self.tag = ""

    def apply(self, body):
        """Apply one answer and return the screen as a new image."""
        magic, tag, width, height, moves, tiles = _HEAD.unpack_from(body)
        if magic != b"RLD1":
            raise ValueError("not a picture")
        # A copy: the window may still be drawing the previous image.
        if self._image is not None and self._image.size == (width, height):
            image = self._image.copy()
        else:
            image = Image.new("RGB", (width, height))
        at = _HEAD.size
        for _ in range(moves):
            sx, sy, w, h, dx, dy = _MOVE.unpack_from(body, at)
            at += _MOVE.size
            image.paste(image.crop((sx, sy, sx + w, sy + h)), (dx, dy))
        for _ in range(tiles):
            x, y, _w, _h, size = _TILE.unpack_from(body, at)
            at += _TILE.size
            with Image.open(io.BytesIO(body[at:at + size])) as tile:
                image.paste(tile.convert("RGB"), (x, y))
            at += size
        self._image, self.tag = image, f"{tag:x}"
        return image
