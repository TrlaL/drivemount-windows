"""Генерирует rsrc_windows_amd64.syso (иконка + манифест для exe) и assets/DriveMount.ico.

Запуск из корня репозитория:  python3 tools/gen_syso.py
"""
import os, struct, sys, zlib

ROOT = sys.argv[1] if len(sys.argv) > 1 else os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
OUT_DIR = ROOT
BG = (0x00, 0x5F, 0xB8)


def in_round_rect(x, y, m=0.03, r=0.22):
    lo, hi = m, 1 - m
    if x < lo or x > hi or y < lo or y > hi:
        return False
    cx = max(lo + r, min(x, hi - r))
    cy = max(lo + r, min(y, hi - r))
    return (x - cx) ** 2 + (y - cy) ** 2 <= r * r


def in_cloud(x, y):
    c = lambda cx, cy, r: (x - cx) ** 2 + (y - cy) ** 2 <= r * r
    return (c(0.35, 0.60, 0.15) or c(0.54, 0.48, 0.20) or c(0.70, 0.61, 0.13)
            or (0.35 <= x <= 0.70 and 0.60 <= y <= 0.74))


def render(size):
    ss = 4 if size <= 64 else 2
    rows = []
    for y in range(size):
        row = bytearray()
        for x in range(size):
            a = wc = 0
            for sy in range(ss):
                for sx in range(ss):
                    fx = (x + (sx + 0.5) / ss) / size
                    fy = (y + (sy + 0.5) / ss) / size
                    if in_round_rect(fx, fy):
                        a += 1
                        if in_cloud(fx, fy):
                            wc += 1
            if a == 0:
                row += b"\0\0\0\0"
                continue
            t = wc / a
            col = [round(c + (255 - c) * t) for c in BG]
            row += bytes(col + [round(255 * a / (ss * ss))])
        rows.append(bytes(row))
    return rows


def png(size, rows):
    raw = b"".join(b"\x00" + r for r in rows)

    def chunk(t, d):
        return struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d) & 0xFFFFFFFF)

    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", size, size, 8, 6, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(raw, 9)) + chunk(b"IEND", b""))


def bmp_dib(size, rows):
    """32-bit DIB для маленьких иконок (надёжнее PNG в старых местах Windows)."""
    hdr = struct.pack("<IiiHHIIiiII", 40, size, size * 2, 1, 32, 0, 0, 0, 0, 0, 0)
    pix = bytearray()
    for r in reversed(rows):  # снизу вверх, BGRA
        for i in range(0, len(r), 4):
            R, G, B, A = r[i:i + 4]
            pix += bytes((B, G, R, A))
    mask_row = ((size + 31) // 32) * 4
    return hdr + bytes(pix) + bytes(mask_row * size)


sizes = [16, 20, 24, 32, 40, 48, 64, 256]
images = []
for sz in sizes:
    rows = render(sz)
    images.append((sz, png(sz, rows) if sz >= 64 else bmp_dib(sz, rows)))

# --- .ico (на всякий случай рядом) ---
ico = struct.pack("<HHH", 0, 1, len(images))
off = 6 + 16 * len(images)
body = b""
for sz, data in images:
    ico += struct.pack("<BBBBHHII", sz % 256, sz % 256, 0, 0, 1, 32, len(data), off)
    off += len(data)
    body += data
os.makedirs(f"{ROOT}/assets", exist_ok=True)
open(f"{ROOT}/assets/DriveMount.ico", "wb").write(ico + body)

# --- ресурсы ---
grp = struct.pack("<HHH", 0, 1, len(images))
for i, (sz, data) in enumerate(images):
    grp += struct.pack("<BBBBHHIH", sz % 256, sz % 256, 0, 0, 1, 32, len(data), i + 1)

manifest = b"""<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity type="win32" name="DriveMount" version="2.0.0.0" processorArchitecture="amd64"/>
  <description>DriveMount</description>
  <dependency><dependentAssembly><assemblyIdentity type="win32" name="Microsoft.Windows.Common-Controls" version="6.0.0.0" processorArchitecture="*" publicKeyToken="6595b64144ccf1df" language="*"/></dependentAssembly></dependency>
  <application xmlns="urn:schemas-microsoft-com:asm.v3"><windowsSettings>
    <dpiAware xmlns="http://schemas.microsoft.com/SMI/2005/WindowsSettings">true/pm</dpiAware>
    <dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2, PerMonitor</dpiAwareness>
  </windowsSettings></application>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1"><application>
    <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
  </application></compatibility>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3"><security><requestedPrivileges>
    <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
  </requestedPrivileges></security></trustInfo>
</assembly>
"""

resources = [(3, i + 1, d) for i, (_, d) in enumerate(images)] + [(14, 1, grp), (24, 1, manifest)]
types = sorted({t for t, _, _ in resources})
align = lambda v, a: (v + a - 1) // a * a

off = 16 + 8 * len(types)
lvl2 = {}
for t in types:
    names = sorted(n for tt, n, _ in resources if tt == t)
    lvl2[t] = (off, names)
    off += 16 + 8 * len(names)
lvl3 = {}
for t, n, _ in resources:
    lvl3[(t, n)] = off
    off += 24
dent = {}
for t, n, _ in resources:
    dent[(t, n)] = off
    off += 16
raw = {}
for t, n, d in resources:
    off = align(off, 8)
    raw[(t, n)] = off
    off += len(d)
total = align(off, 8)

buf = bytearray(total)
hdr = lambda o, cnt: struct.pack_into("<IIHHHH", buf, o, 0, 0, 0, 0, 0, cnt)
hdr(0, len(types))
for i, t in enumerate(types):
    struct.pack_into("<II", buf, 16 + 8 * i, t, lvl2[t][0] | 0x80000000)
for t in types:
    o, names = lvl2[t]
    hdr(o, len(names))
    for i, n in enumerate(names):
        struct.pack_into("<II", buf, o + 16 + 8 * i, n, lvl3[(t, n)] | 0x80000000)
relocs = []
for t, n, d in resources:
    o = lvl3[(t, n)]
    hdr(o, 1)
    struct.pack_into("<II", buf, o + 16, 0x0409, dent[(t, n)])
    struct.pack_into("<IIII", buf, dent[(t, n)], raw[(t, n)], len(d), 0, 0)
    relocs.append(dent[(t, n)])
    buf[raw[(t, n)]:raw[(t, n)] + len(d)] = d

raw_ptr = 20 + 40
rel_ptr = raw_ptr + total
sym_ptr = rel_ptr + 10 * len(relocs)
coff = struct.pack("<HHIIIHH", 0x8664, 1, 0, sym_ptr, 1, 0, 0)
sec = struct.pack("<8sIIIIIIHHI", b".rsrc", 0, 0, total, raw_ptr, rel_ptr, 0, len(relocs), 0, 0x40000040)
rel = b"".join(struct.pack("<IIH", r, 0, 3) for r in relocs)  # IMAGE_REL_AMD64_ADDR32NB
sym = struct.pack("<8sIhHBB", b".rsrc", 0, 1, 0, 3, 0)
open(f"{OUT_DIR}/rsrc_windows_amd64.syso", "wb").write(coff + sec + bytes(buf) + rel + sym + struct.pack("<I", 4))
print("ok", total, "bytes of resources,", len(relocs), "relocs")
