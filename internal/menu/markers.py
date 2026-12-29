# Marks files and folders in cdx drives: a check if on this device, a hollow
# check if some of it is, a cloud if not.
import json, os
from urllib.parse import quote
from gi.repository import Gio, GLib, GObject, @FM@

HOME = os.path.expanduser("~/.config/cdx")
MARKS = {"local": "local", "uploading": "local", "partial": "partial"}
ENTRIES = {}  # (account, folder) -> {file name: what the drive says}, also for the menu


def accounts():
    try:
        with open(HOME + "/state.json") as f:
            return [(a["name"], a["mountpoint"]) for a in json.load(f)["accounts"]]
    except (OSError, ValueError, KeyError, TypeError):
        return []


def listing(name, folder, done):
    """Gives done the marks of everything in a folder, by file name."""
    # No threads: file managers never let a Python thread run.
    client = Gio.SocketClient()
    client.set_timeout(10)
    body = Gio.MemoryOutputStream.new_resizable()

    def connected(client, result):
        try:
            conn = client.connect_finish(result)
            request = "GET /ls?path=" + quote(folder) + " HTTP/1.0\r\nHost: cdx\r\n\r\n"
            conn.get_output_stream().write_all(request.encode(), None)
        except GLib.Error:
            return done({})
        flags = Gio.OutputStreamSpliceFlags.CLOSE_SOURCE | Gio.OutputStreamSpliceFlags.CLOSE_TARGET
        body.splice_async(conn.get_input_stream(), flags, GLib.PRIORITY_DEFAULT, None, received, conn)

    def received(body, result, conn):
        try:
            body.splice_finish(result)
            head, _, text = body.steal_as_bytes().get_data().partition(b"\r\n\r\n")
            entries = json.loads(text) if head.split()[1:2] == [b"200"] else None
            known = {os.path.basename(e["path"]): e for e in entries or []}
            marks = {b: MARKS.get(e["status"], "online") for b, e in known.items()}
            ENTRIES[name, folder] = known
        except (GLib.Error, ValueError, KeyError, TypeError):
            marks = {}
        done(marks)

    client.connect_async(Gio.UnixSocketAddress.new(HOME + "/run/" + name + ".sock"), None, connected)


class CdxMarkers(GObject.GObject, @FM@.InfoProvider):
    def __init__(self):
        super().__init__()
        self.folders = {}  # (account, folder) -> marks
        self.shown = {}  # (account, folder) -> {file name: file}
        self.asked = set()  # folders waiting for an answer
        GLib.timeout_add_seconds(4, self.refresh)

    def update_file_info(self, file):
        # Only what is known already: file managers wait for this.
        at = file.get_location().get_path()
        for name, root in accounts() if at else []:
            if at.startswith(root + "/"):
                folder, base = os.path.split(at[len(root) + 1:])
                key = (name, folder)
                self.shown.setdefault(key, {})[base] = file
                if key not in self.folders:
                    self.ask(key)
                mark = self.folders.get(key, {}).get(base)
                if mark:
                    file.add_emblem("cdx-" + mark)
                break

    def ask(self, key):
        if key not in self.asked:
            self.asked.add(key)
            listing(*key, lambda marks: self.apply(key, marks))

    def refresh(self):
        for key in list(self.shown):
            self.ask(key)
        return True

    def apply(self, key, marks):
        self.asked.discard(key)
        old = self.folders.get(key, {})
        self.folders[key] = marks
        files = self.shown.get(key, {})
        for base, file in list(files.items()):
            if file.is_gone():
                del files[base]
            elif old.get(base) != marks.get(base):
                file.invalidate_extension_info()
        if not files:
            self.shown.pop(key, None)
            self.folders.pop(key, None)
            ENTRIES.pop(key, None)
