# A stand-in for OneDrive: the parts of Microsoft Graph that reading files needs.
import calendar, json, os, re, sys, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, unquote, urlparse
root, port = sys.argv[1], int(sys.argv[2])
import base64
class Ids(dict):
    def __missing__(self, k): return bytes.fromhex(k[2:]).decode() if k.startswith('D!') else {}[k]
ids = Ids({'root': ''}); known = {}; lock = threading.Lock()
def quick(p):
    st = os.stat(p); k = (p, st.st_mtime_ns, st.st_size)
    if k not in known:
        x = 0; n = 0
        with open(p, 'rb') as f:
            while b := f.read(160): x ^= int.from_bytes(b.ljust(160, b'\0'), 'little'); n += len(b)
        c = x.to_bytes(160, 'little'); h = bytearray(21)
        for i, v in enumerate(c):
            bit = i * 11 % 160; w = v << (bit % 8); h[bit // 8] ^= w & 255; h[bit // 8 + 1] ^= w >> 8
        h[0] ^= h[20]
        for i, v in enumerate(n.to_bytes(8, 'little')): h[12 + i] ^= v
        known[k] = base64.b64encode(bytes(h[:20])).decode()
    return known[k]
def item(rel):
    p = os.path.join(root, rel); st = os.stat(p); i = 'D!' + rel.encode().hex() if rel else 'root'; ids[i] = rel
    t = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(st.st_mtime)); par = os.path.dirname(rel)
    o = {'id': i, 'name': os.path.basename(rel) or 'root', 'size': st.st_size, 'createdDateTime': t, 'lastModifiedDateTime': t, 'fileSystemInfo': {'createdDateTime': t, 'lastModifiedDateTime': t},
         'parentReference': {'driveId': 'D', 'id': 'D!' + par.encode().hex() if par else 'root', 'path': '/drive/root:' + ('/' + par if par else ''), 'driveType': 'personal'}}
    if os.path.isdir(p): o['folder'] = {'childCount': len(os.listdir(p))}
    else: o['file'] = {'mimeType': 'video/mp4', 'hashes': {'quickXorHash': quick(p)}}
    if not rel: o['root'] = {}
    return o
seen = []  # what the drive held each time somebody asked what changed
def changes(token):
    # Like Microsoft's for work and school: no paths, no names of deleted things,
    # and the folders above each change. With <root>.forget it has lost the place.
    now = {}
    for d, ds, fs in os.walk(root):
        for n in ds + fs:
            r = os.path.relpath(os.path.join(d, n), root)
            try: st = os.stat(os.path.join(root, r))
            except OSError: continue
            now[r] = (0 if n in ds else st.st_mtime_ns, 0 if n in ds else st.st_size)
    old = seen[int(token)] if token.isdigit() else now; out = {}
    def add(r, gone=False):
        up = os.path.dirname(r)
        if r: add(up)
        if r in out: return
        o = {'id': 'D!' + r.encode().hex() if r else 'ROOTID', 'parentReference': {'driveId': 'D', 'id': 'D!' + up.encode().hex() if up else 'ROOTID'}}
        if gone: o['deleted'] = {'state': 'deleted'}
        elif r and r not in now: return
        else:
            if not r: o['root'] = {}; del o['parentReference']['id']
            o['name'] = os.path.basename(r) or 'root'; o['folder' if not r or os.path.isdir(os.path.join(root, r)) else 'file'] = {}
        out[r] = o
    for r in now:
        if now[r] != old.get(r): add(r)
    for r in old:
        if r not in now: add(r, True)
    seen.append(now); return list(out.values()), len(seen) - 1
def room():  # <root>.room holds how many bytes the drive takes in all
    if not os.path.exists(root + '.room'): return 1 << 39
    return int(open(root + '.room').read()) - sum(os.path.getsize(os.path.join(d, f)) for r in (root, root + '.up') for d, _, fs in os.walk(r) for f in fs)
class H(BaseHTTPRequestHandler):
    def parse_request(self):  # with <root>.mute the cloud takes questions and says nothing
        ok = super().parse_request()
        while ok and os.path.exists(root + '.mute'): time.sleep(.2)
        return ok
    protocol_version = 'HTTP/1.1'
    def log_message(self, *a): pass
    def js(self, o, code=200):
        time.sleep(float(os.environ.get('LAG', '0')))
        b = json.dumps(o).encode(); self.send_response(code); self.send_header('Content-Type', 'application/json'); self.send_header('Content-Length', str(len(b))); self.end_headers(); self.wfile.write(b)
    def do_HEAD(self): self.js({})
    def do_GET(self):
        u = unquote(urlparse(self.path).path); print(self.command, u, self.headers.get('Range'), flush=True)
        if u.startswith('/dl/'): return self.dl(bytes.fromhex(u[6:]).decode())
        u = u.split('/drives/D', 1)[1] if '/drives/D' in u else u
        try:
            if u == '': return self.js({'id': 'D', 'driveType': 'personal', 'quota': {'total': 1 << 40, 'used': 1 << 30, 'remaining': max(0, room())}})
            if 'delta' in u:
                if os.path.exists(root + '.forget') and 'token=latest' not in self.path: os.remove(root + '.forget'); return self.js({'error': {'code': 'resyncRequired', 'message': 'Resync required.'}}, 410)
                with lock: new, t = changes((parse_qs(urlparse(self.path).query).get('token') or [''])[0])
                return self.js({'value': new, '@odata.deltaLink': f'http://127.0.0.1:{port}/v1.0/drives/D/root/delta?token={t}'})
            m = re.match(r'/items/([^/:]+)/children', u)
            if m: r = ids[m[1]]; return self.js({'value': [item(os.path.join(r, n)) for n in sorted(os.listdir(os.path.join(root, r)))]})
            m = re.match(r'/items/([^/:]+)/content', u)
            if m:
                self.send_response(302); self.send_header('Location', f'http://127.0.0.1:{port}/dl/{m[1]}'); self.send_header('Content-Length', '0'); self.end_headers(); return
            m = re.match(r'/items/([^/:]+):/(.+?):?$', u) or re.match(r'/(root):/(.+?):?$', u)
            if m: return self.js(item(os.path.join(ids[m[1]], m[2])))
            m = re.match(r'/items/([^/:]+)$', u) or re.match(r'/(root)$', u)
            if m: return self.js(item(ids[m[1]]))
        except (OSError, KeyError): pass
        self.js({'error': {'code': 'itemNotFound', 'message': 'no ' + u}}, 404)
    def dl(self, rel):
        p = os.path.join(root, rel); n = os.path.getsize(p); a, b = 0, n - 1
        m = re.match(r'bytes=(\d*)-(\d*)', self.headers.get('Range') or '')
        if m and m[1]: a = int(m[1]); b = min(int(m[2]), n - 1) if m[2] else n - 1
        elif m: a = n - int(m[2])
        self.send_response(206 if m else 200); self.send_header('Content-Type', 'video/mp4'); self.send_header('Content-Length', str(b - a + 1)); self.send_header('Accept-Ranges', 'bytes')
        if m: self.send_header('Content-Range', f'bytes {a}-{b}/{n}')
        self.end_headers()
        with open(p, 'rb') as f:
            f.seek(a); left = b - a + 1; sent = 0; bad = os.path.exists(root + '.bad') and a == 0
            if bad and open(root + '.bad').read().strip() == 'once': os.remove(root + '.bad')
            try:
                while left > 0:
                    d = f.read(min(1 << 18, left))
                    if bad: d = d[:100] + bytes([d[100] ^ 1]) + d[101:]; bad = False
                    self.wfile.write(d); self.wfile.flush(); sent += len(d); left -= len(d)
                    while sent > 1000000 and os.path.exists(root + '.stall'): time.sleep(.2)  # a connection that hangs
                    time.sleep(float(os.environ.get('SLOW', '.01')))
            except OSError: self.close_connection = True
            print('SENT', rel, a, sent, flush=True)
def _del(self):
    u = unquote(urlparse(self.path).path); i = u.rsplit('/items/', 1)[1]; print('DELETE', i, flush=True)
    rel = ids[i]; o = item(rel); os.makedirs(root + '.bin', exist_ok=True); os.rename(os.path.join(root, rel), os.path.join(root + '.bin', str(len(gone)))); gone[i] = (len(gone), rel, o)
    self.send_response(204); self.end_headers()
def _post(self):
    n = int(self.headers.get('Content-Length') or 0); b = json.loads(self.rfile.read(n) or b'{}'); u = unquote(urlparse(self.path).path); i = u.rsplit('/items/', 1)[1].split('/')[0]; print('POST', u, b, flush=True)
    if i not in gone or not u.endswith('/restore'): return self.js({'error': {'code': 'itemNotFound', 'message': 'gone'}}, 404)
    k, rel, o = gone[i]; par = ids.get(b.get('parentReference', {}).get('id'), os.path.dirname(rel)); new = os.path.join(par, b.get('name') or os.path.basename(rel))
    if os.path.exists(os.path.join(root, new)): return self.js({'error': {'code': 'nameAlreadyExists', 'message': 'exists'}}, 409)
    os.rename(os.path.join(root + '.bin', str(k)), os.path.join(root, new)); del gone[i]; self.js(item(new))
# Uploads: small files at once, larger ones in pieces. UPSLOW is the time each piece takes.
def _name(u):
    m = re.search(r'/items/([^/:]+):/(.+?):/(content|createUploadSession)', u) or re.search(r'/(root):/(.+?):/(content|createUploadSession)', u)
    return os.path.join(ids[m[1]], m[2])
def _write(self, rel, at, n, last):
    os.makedirs(root + '.up', exist_ok=True); part = os.path.join(root + '.up', rel.encode().hex())
    with open(part, 'r+b' if at and os.path.exists(part) else 'wb') as f:
        f.seek(at)
        while n > 0:
            d = self.rfile.read(min(1 << 16, n))
            if not d: self.close_connection = True; return False
            f.write(d); n -= len(d); time.sleep(float(os.environ.get('UPSLOW', '0')))
    if last: os.replace(part, os.path.join(root, rel)); dated(rel, dates.pop(rel, {})); print('RECEIVED', rel, flush=True)
    return True
def _put(self):
    u = unquote(urlparse(self.path).path); n = int(self.headers.get('Content-Length') or 0); print('PUT', u, self.headers.get('Content-Range'), n, flush=True)
    if n > room():
        self.rfile.read(n); return self.js({'error': {'code': 'quotaLimitReached', 'message': 'Insufficient Space Available'}}, 507)
    if not u.startswith('/up/'):
        rel = _name(u); return _write(self, rel, 0, n, True) and self.js(item(rel), 201)
    rel = bytes.fromhex(u[4:]).decode(); a, b, size = map(int, re.match(r'bytes (\d+)-(\d+)/(\d+)', self.headers['Content-Range']).groups())
    if _write(self, rel, a, n, b + 1 == size): self.js(item(rel), 201) if b + 1 == size else self.js({'nextExpectedRanges': [f'{b + 1}-']}, 202)
_restore = _post
def _post(self):
    u = unquote(urlparse(self.path).path)
    if u.endswith('/createLink'):
        b = json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0)) or b'{}'); return self.js({'id': 'p', 'link': {'type': b.get('type'), 'scope': b.get('scope'), 'webUrl': f"https://1drv.example/{b.get('type')}/{b.get('scope')}/" + u.rsplit('/items/', 1)[1].split('/')[0]}}, 201)
    if u.endswith('/children'):  # a new folder
        b = json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0))); rel = os.path.join(ids[u.rsplit('/items/', 1)[1].split('/')[0]], b['name']); print('MKDIR', rel, flush=True)
        try: os.mkdir(os.path.join(root, rel))
        except FileExistsError: return self.js({'error': {'code': 'nameAlreadyExists', 'message': 'exists'}}, 409)
        return self.js(item(rel), 201)
    if not u.endswith('/createUploadSession'): return _restore(self)
    dates[_name(u)] = json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0)) or b'{}').get('item', {}); print('POST', u, flush=True)
    self.js({'uploadUrl': f'http://127.0.0.1:{port}/up/' + _name(u).encode().hex(), 'expirationDateTime': '2099-01-01T00:00:00Z', 'nextExpectedRanges': ['0-']})
def dated(rel, b):
    t = b.get('fileSystemInfo', {}).get('lastModifiedDateTime')
    if t: t = calendar.timegm(time.strptime(t[:19], '%Y-%m-%dT%H:%M:%S')); os.utime(os.path.join(root, rel), (t, t))
def _patch(self):
    b = json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0)) or b'{}'); dated(ids[re.search(r'/items/([^/:]+)', unquote(urlparse(self.path).path))[1]], b); self.js(item(ids[re.search(r'/items/([^/:]+)', unquote(urlparse(self.path).path))[1]]))
_get = H.do_GET
def _sessions(self):
    if not self.path.startswith('/up/'): return _get(self)
    part = os.path.join(root + '.up', self.path[4:]); self.js({'nextExpectedRanges': [f'{os.path.getsize(part) if os.path.exists(part) else 0}-']})
H.do_PUT = _put; H.do_PATCH = _patch; H.do_GET = _sessions
gone = {}; dates = {}; H.do_DELETE = _del; H.do_POST = _post
ThreadingHTTPServer(('127.0.0.1', port), H).serve_forever()
