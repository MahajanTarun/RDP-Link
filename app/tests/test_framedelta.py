import io
import struct

import pytest

Image = pytest.importorskip("PIL.Image")

from rdp_manager.framedelta import Picture          # noqa: E402


def tile(x, y, w, h, colour):
    out = io.BytesIO()
    Image.new("RGB", (w, h), colour).save(out, "JPEG", quality=95)
    return struct.pack(">4HI", x, y, w, h, len(out.getvalue())) + out.getvalue()


def body(tag, size, moves=(), tiles=()):
    return (struct.pack(">4sQHHHH", b"RLD1", tag, *size, len(moves), len(tiles))
            + b"".join(struct.pack(">6H", *m) for m in moves) + b"".join(tiles))


def near(a, b):
    return all(abs(x - y) < 12 for x, y in zip(a, b))


def test_moves_then_tiles():
    picture = Picture()
    first = picture.apply(body(0xAB, (64, 64), tiles=[tile(0, 0, 64, 64, (250, 250, 250))]))
    assert picture.tag == "ab"
    red = picture.apply(body(2, (64, 64), tiles=[tile(0, 0, 16, 16, (200, 0, 0))]))
    assert near(first.getpixel((4, 4)), (250, 250, 250)), "an image in use was changed"
    assert near(red.getpixel((4, 4)), (200, 0, 0))
    moved = picture.apply(body(3, (64, 64), moves=[(0, 0, 16, 16, 32, 32)],
                               tiles=[tile(0, 0, 16, 16, (0, 0, 200))]))
    assert near(moved.getpixel((36, 36)), (200, 0, 0))
    assert near(moved.getpixel((4, 4)), (0, 0, 200))


def test_reset_and_bad_data():
    picture = Picture()
    picture.apply(body(7, (16, 16), tiles=[tile(0, 0, 16, 16, (0, 0, 0))]))
    picture.reset()
    assert picture.tag == ""
    with pytest.raises(ValueError):
        picture.apply(b"nope" + bytes(16))
