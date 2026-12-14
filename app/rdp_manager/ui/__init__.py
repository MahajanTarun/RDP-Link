"""UI package: thin tkinter launcher (the GUI never blocks the connect path)."""

import threading


def run_async(widget, work, done=None, poll_ms=40):
    """Run blocking `work()` off the Tk thread; call `done(result, error)` on it.

    Network requests and helper processes can take seconds; run on the Tk
    thread they freeze the whole window. The worker never touches Tk: the
    result is picked up by a timer on the Tk thread, so this is also safe
    before the main loop has started.
    """
    box = []

    def runner():
        try:
            box.append((work(), None))
        except Exception as exc:  # noqa: BLE001 - handed to `done`
            box.append((None, exc))

    def poll():
        try:
            if not box:
                widget.after(poll_ms, poll)
                return
            alive = bool(widget.winfo_exists())
        except Exception:  # noqa: BLE001 - the window was closed meanwhile
            return
        if alive and done is not None:
            done(*box[0])

    threading.Thread(target=runner, daemon=True).start()
    widget.after(poll_ms, poll)


def draw_when_shown(root):
    """Work around Tk on macOS leaving boxes and lists blank.

    An Entry or Listbox that first appears on a later notebook tab is not
    painted until something uncovers it, so ask for that when it is mapped.
    """
    if root.tk.call("tk", "windowingsystem") != "aqua":
        return

    def redraw(event):
        widget = event.widget

        def expose():
            try:
                widget.event_generate("<Expose>")
            except Exception:
                pass                     # closed in the meantime

        widget.after(30, expose)

    for kind in ("Entry", "Listbox", "Canvas"):
        root.bind_class(kind, "<Map>", redraw, add="+")
