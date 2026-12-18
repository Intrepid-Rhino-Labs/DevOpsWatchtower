#!/usr/bin/env python3
"""Make the dashboard's built-in icons from the rhino in its logo (web/public/logo-light.svg, from the
DevOps family logo kit): icon.svg, and the PNGs an installed app and a home screen use. Needs rsvg-convert
(brew install librsvg). Run from anywhere: python3 web/brand/make-icons.py"""
import pathlib
import re
import subprocess
import tempfile

public = pathlib.Path(__file__).resolve().parent.parent / "public"
logo = (public / "logo-light.svg").read_text()
# The rhino is the logo's first group, drawn at scale 0.259 from art about 530 by 620 units.
rhino = re.search(r'<g transform="translate\(4 4\) scale\(0\.259\)">(.*?)</g>', logo).group(1)
BG = "#F5F5F7"


def square(rx, tx, ty, scale, title="DevOpsWatchtower"):
    return (f'<svg xmlns="http://www.w3.org/2000/svg" width="640" height="640" viewBox="0 0 640 640" role="img">'
            f'<title>{title}</title><rect width="640" height="640" rx="{rx}" fill="{BG}"/>'
            f'<g transform="translate({tx} {ty}) scale({scale})">{rhino}</g></svg>')


# The icon: rounded corners, as DevOpsObserve's. The full-bleed one is for systems that round or mask it
# themselves; the maskable one keeps the rhino inside the central 80% circle.
icon = square(140, 129.2, 96.8, 0.72)
full = square(0, 129.2, 96.8, 0.72)
maskable = square(0, 161, 134, 0.6)
(public / "icon.svg").write_text(icon + "\n")
with tempfile.TemporaryDirectory() as tmp:
    for name, svg, size in [("icon-192.png", icon, 192), ("icon-512.png", icon, 512),
                            ("apple-touch-icon.png", full, 180), ("icon-maskable-512.png", maskable, 512)]:
        src = pathlib.Path(tmp) / "in.svg"
        src.write_text(svg)
        subprocess.run(["rsvg-convert", "-w", str(size), "-h", str(size), "-o", str(public / name), str(src)], check=True)
        print(name, size)
