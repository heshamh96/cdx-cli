# Adds the cdx actions to the right-click menu of GNOME Files, inside cdx drives.
import json, os, subprocess
from gi.repository import GObject, Nautilus

try:
    import cdx_markers  # knows what is on this device
except ImportError:
    cdx_markers = None

HOME = os.path.expanduser("~/.config/cdx")
MENU = os.path.expanduser("~/.local/share/cdx/menu.json")


def load(path):
    try:
        with open(path) as f:
            return json.load(f)
    except (OSError, ValueError):
        return {}


def known(path, drives):
    """What is known about a file in a drive. None if it is in none, or a drive itself."""
    for d in drives:
        if path and path.startswith(d.get("mountpoint", "\0") + "/"):
            folder, base = os.path.split(path[len(d["mountpoint"]) + 1:])
            return getattr(cdx_markers, "ENTRIES", {}).get((d.get("name"), folder), {}).get(base, {})
    return None


def fits(action, files):
    """Leaves out what would do nothing. What isn't known yet is offered."""
    if action == "download":
        return not all(f.get("status") in ("local", "uploading", "downloading") for f in files)
    if action == "keep":
        return not all(f.get("kept") for f in files)
    if action == "unkeep":
        return all(f.get("kept", True) for f in files)
    return True


class CdxMenu(GObject.GObject, Nautilus.MenuProvider):
    def get_file_items(self, *args):
        paths = [f.get_location().get_path() for f in args[-1]]
        drives = load(HOME + "/state.json").get("accounts") or []
        files = [known(p, drives) for p in paths]
        if not files or None in files:
            return []
        # Read each time, so that an update shows up while Files is running.
        menu, items = load(MENU), []
        for a in menu.get("actions", []):
            if fits(a["id"], files):
                item = Nautilus.MenuItem(name="Cdx::" + a["id"], label=a["label"])
                item.connect("activate", lambda _, id=a["id"]: subprocess.Popen(menu["cmd"] + ["menu", "run", id] + paths))
                items.append(item)
        return items
