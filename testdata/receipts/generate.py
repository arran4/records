#!/usr/bin/env python3
"""Generate the synthetic receipt photographs used by workflow tests.

Merchants, dates and amounts are fictional. Requires Pillow:
  python3 testdata/receipts/generate.py
"""
import os
from PIL import Image, ImageDraw, ImageFont

FONT = "/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf"
OUT = os.path.dirname(os.path.abspath(__file__))

GROCER = [
    "EXAMPLE GROCER",
    "Fictional Mall, Sydney NSW",
    "Date: 2026-03-14  14:02",
    "------------------------------",
    "Milk 2L                   3.20",
    "Bread loaf                4.50",
    "Bananas 1.2kg @ 4.90/kg   5.88",
    "Member discount          -1.00",
    "------------------------------",
    "TOTAL AUD                12.58",
    "GST included              1.14",
    "VISA ****0000",
]
HARDWARE = [
    "EXAMPLE HARDWARE",
    "Sample Road, Ringwood VIC",
    "Date: 2026-03-15  10:31",
    "------------------------------",
    "Screws 100pk  2 @ 6.50   13.00",
    "Drill bit set 1 @ 24.95  24.95",
    "------------------------------",
    "TOTAL AUD                37.95",
    "GST included              3.45",
]
CAFE = [
    "EXAMPLE CAFE",
    "Date: 2026-03-16  08:15",
    "------------------------------",
    "Flat white                4.50",
    "Flat white                4.50",
    "Toastie                   9.00",
    "Orange juice              5.50",
    "Carrot cake               6.00",
    "Pot of tea                4.00",
    "------------------------------",
    "TOTAL AUD                33.50",
]

def render(lines, name, skew=0):
    font = ImageFont.truetype(FONT, 26)
    h = 40 + 38 * len(lines)
    img = Image.new("RGB", (600, h), (250, 248, 240))
    d = ImageDraw.Draw(img)
    for i, ln in enumerate(lines):
        d.text((24, 20 + 38 * i), ln, fill=(20, 20, 20), font=font)
    if skew:
        img = img.rotate(skew, expand=True, fillcolor=(120, 110, 100))
    img.save(os.path.join(OUT, name), optimize=True)

render(GROCER, "grocer.png", 1.5)
Image.open(os.path.join(OUT, "grocer.png")).convert("RGB").save(os.path.join(OUT, "grocer.jpg"), quality=85)
render(HARDWARE, "hardware.png")
# Two overlapping photographs of one long cafe receipt: rows 4-6 appear in both.
render(CAFE[:7], "cafe_scan1.png")
render(CAFE[3:], "cafe_scan2.png")
