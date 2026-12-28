# Marks files in cdx drives: online only, on this device, or always kept.
import http.client, json, os, socket, threading, time
from urllib.parse import quote
from gi.repository import GLib, GObject, @FM@

HOME = os.path.expanduser("~/.config/cdx")


def accounts():
    try:
        with open(HOME + "/state.json") as f:
            return [(a["name"], a["mountpoint"]) for a in json.load(f)["accounts"]]
    except (OSError, ValueError, KeyError, TypeError):
        return []


class Socket(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("cdx", timeout=10)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.path)


def listing(name, folder):
    """Marks of everything in a folder, by file name."""
    c = Socket(HOME + "/run/" + name + ".sock")
    try:
        c.request("GET", "/ls?path=" + quote(folder))
        r = c.getresponse()
        entries = json.loads(r.read()) if r.status == 200 else None
    finally:
        c.close()
    return {os.path.basename(e["path"]): "kept" if e["kept"] else e["status"] for e in entries or []}


class CdxMarkers(GObject.GObject, @FM@.InfoProvider):
    def __init__(self):
        super().__init__()
        self.folders = {}  # (account, folder) -> marks
        self.shown = {}  # (account, folder) -> {file name: file}
        self.wake = threading.Event()
        threading.Thread(target=self.watch, daemon=True).start()

    def update_file_info(self, file):
        # Only what is known already: file managers wait for this.
        at = file.get_location().get_path()
        for name, root in accounts() if at else []:
            if at.startswith(root + "/"):
                folder, base = os.path.split(at[len(root) + 1:])
                key = (name, folder)
                self.shown.setdefault(key, {})[base] = file
                if key not in self.folders:
                    self.wake.set()
                mark = self.folders.get(key, {}).get(base)
                if mark in ("online", "partial", "local", "kept", "uploading"):
                    file.add_emblem("cdx-" + mark)
                break

    def watch(self):
        while True:
            self.wake.wait(4)
            self.wake.clear()
            time.sleep(0.2)  # a folder asks for its files one by one
            for key in list(self.shown):
                try:
                    marks = listing(*key)
                except (OSError, ValueError, KeyError, http.client.HTTPException):
                    marks = {}
                GLib.idle_add(self.apply, key, marks)

    def apply(self, key, marks):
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
        return False
