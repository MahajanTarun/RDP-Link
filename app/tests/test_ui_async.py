"""run_async: blocking work leaves the Tk thread, results come back on it."""

import threading
import time

from rdp_manager.ui import run_async


class FakeWidget:
    """Stands in for a Tk widget: after() queues, pump() is the main loop."""

    def __init__(self):
        self.queue = []
        self.alive = True
        self.after_threads = set()

    def after(self, _ms, callback):
        if not self.alive:
            raise RuntimeError("application has been destroyed")
        self.after_threads.add(threading.current_thread())
        self.queue.append(callback)

    def winfo_exists(self):
        return self.alive

    def pump(self, until, timeout=5.0):
        end = time.time() + timeout
        while not until() and time.time() < end:
            pending, self.queue = self.queue, []
            for callback in pending:
                callback()
            time.sleep(0.005)
        return until()


def test_work_runs_off_the_ui_thread_and_done_runs_on_it():
    widget, seen = FakeWidget(), {}
    release = threading.Event()

    def work():
        seen["work_thread"] = threading.current_thread()
        release.wait(5)                      # a slow network call
        return 42

    def done(result, error):
        seen["done_thread"] = threading.current_thread()
        seen["result"], seen["error"] = result, error

    started = time.time()
    run_async(widget, work, done)
    assert time.time() - started < 1.0       # the caller is not blocked
    assert "result" not in seen
    release.set()
    assert widget.pump(lambda: "result" in seen)
    assert seen["result"] == 42 and seen["error"] is None
    assert seen["work_thread"] is not threading.main_thread()
    assert seen["done_thread"] is threading.main_thread()
    # Tk is only ever touched from the UI thread.
    assert widget.after_threads == {threading.main_thread()}


def test_errors_are_delivered_not_raised_in_the_worker():
    widget, seen = FakeWidget(), {}

    def work():
        raise OSError("relay unreachable")

    run_async(widget, work, lambda result, error: seen.update(error=error))
    assert widget.pump(lambda: "error" in seen)
    assert isinstance(seen["error"], OSError)


def test_closed_window_drops_the_result_quietly():
    widget, seen = FakeWidget(), {}
    release = threading.Event()
    run_async(widget, lambda: release.wait(5),
              lambda result, error: seen.update(called=True))
    widget.alive = False                     # the window was closed
    release.set()
    widget.pump(lambda: False, timeout=0.3)
    assert seen == {}
