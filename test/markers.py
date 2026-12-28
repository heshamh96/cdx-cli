# Runs a file manager add-on against a live drive: markers.py <add-on> <mountpoint> <name>=<local|online>...
import importlib.util, os, sys, threading, types
import gi.repository
from gi.repository import Gio, GLib

class InfoProvider:
    pass

for fm in "Nautilus", "Nemo", "Caja":
    stub = types.ModuleType(fm)
    stub.InfoProvider = InfoProvider
    sys.modules["gi.repository." + fm] = stub
    setattr(gi.repository, fm, stub)

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location("markers", sys.argv[1])
markers = importlib.util.module_from_spec(spec)
spec.loader.exec_module(markers)
markers.HOME = os.environ["CDX_HOME"]
provider = markers.CdxMarkers()
want = dict(a.split("=") for a in sys.argv[3:])
got = {}
loop = GLib.MainLoop()

class File:
    def __init__(self, name):
        self.name = name

    def get_location(self):
        return Gio.File.new_for_path(sys.argv[2] + "/" + self.name)

    def is_gone(self):
        return False

    def add_emblem(self, emblem):
        got[self.name] = emblem.removeprefix("cdx-")
        if len(got) == len(want):
            loop.quit()

    def invalidate_extension_info(self):
        provider.update_file_info(self)

for name in want:
    provider.update_file_info(File(name))
GLib.timeout_add_seconds(5, loop.quit)
loop.run()
if threading.active_count() > 1:
    sys.exit("uses a thread, which file managers never let run")
if got != want:
    sys.exit(f"marks are {got}, want {want}")
