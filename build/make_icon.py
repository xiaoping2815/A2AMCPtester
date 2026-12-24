"""Generate the A2AMCP Tester application icon.

Usage: python build/make_icon.py
Outputs:
  build/appicon.png           1024x1024 master icon (used by Wails for macOS/Windows)
  build/windows/icon.ico      multi-size Windows icon
  build/darwin/iconfile.icns  macOS icon (when Pillow supports ICNS writing)
  frontend/public/icon.png    browser favicon / header logo
"""

from __future__ import annotations

import os
from pathlib import Path

from PIL import Image, ImageDraw, ImageFilter, ImageFont

ROOT = Path(__file__).resolve().parent.parent
BUILD = ROOT / "build"
FRONTEND_PUBLIC = ROOT / "frontend" / "public"

S = 2048  # supersampled canvas
OUT = 1024


def lerp(a: float, b: float, t: float) -> float:
    return a + (b - a) * t


def gradient_background(size: int) -> Image.Image:
    """Diagonal deep-blue -> cyan gradient with a soft top-left glow."""
    top_left = (29, 78, 216)     # #1D4ED8
    bottom_right = (8, 145, 178) # #0891B2
    img = Image.new("RGB", (size, size))
    px = img.load()
    for y in range(size):
        for x in range(size):
            t = (x + y) / (2 * (size - 1))
            # ease-in-out for a richer mid-tone
            t = t * t * (3 - 2 * t)
            r = int(lerp(top_left[0], bottom_right[0], t))
            g = int(lerp(top_left[1], bottom_right[1], t))
            b = int(lerp(top_left[2], bottom_right[2], t))
            px[x, y] = (r, g, b)
    # soft radial highlight top-left
    glow = Image.new("RGBA", (size, size), (0, 0, 0, 0))
    gd = ImageDraw.Draw(glow)
    gd.ellipse((-size * 0.35, -size * 0.45, size * 0.75, size * 0.65), fill=(255, 255, 255, 38))
    glow = glow.filter(ImageFilter.GaussianBlur(size * 0.10))
    img = Image.alpha_composite(img.convert("RGBA"), glow)
    # subtle bottom-right darkening for depth
    shade = Image.new("RGBA", (size, size), (0, 0, 0, 0))
    sd = ImageDraw.Draw(shade)
    sd.ellipse((size * 0.55, size * 0.55, size * 1.35, size * 1.35), fill=(0, 20, 60, 55))
    shade = shade.filter(ImageFilter.GaussianBlur(size * 0.12))
    return Image.alpha_composite(img, shade)


def rounded_mask(size: int, radius: int) -> Image.Image:
    mask = Image.new("L", (size, size), 0)
    ImageDraw.Draw(mask).rounded_rectangle((0, 0, size - 1, size - 1), radius=radius, fill=255)
    return mask


def find_font(size: int) -> ImageFont.FreeTypeFont:
    candidates = [
        r"C:\Windows\Fonts\segoeuib.ttf",
        r"C:\Windows\Fonts\arialbd.ttf",
        "/System/Library/Fonts/Supplemental/Arial Bold.ttf",
        "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf",
    ]
    for path in candidates:
        if os.path.exists(path):
            return ImageFont.truetype(path, size)
    return ImageFont.load_default()


def draw_centered_text(layer: Image.Image, text: str, font: ImageFont.FreeTypeFont, cx: int, cy: int, fill):
    d = ImageDraw.Draw(layer)
    bbox = d.textbbox((0, 0), text, font=font)
    w, h = bbox[2] - bbox[0], bbox[3] - bbox[1]
    d.text((cx - w / 2 - bbox[0], cy - h / 2 - bbox[1]), text, font=font, fill=fill)


def build_master() -> Image.Image:
    bg = gradient_background(S)
    mask = rounded_mask(S, int(S * 0.225))
    icon = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    icon.paste(bg, (0, 0), mask)

    # inner rim highlight
    rim = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    rd = ImageDraw.Draw(rim)
    rd.rounded_rectangle((10, 10, S - 11, S - 11), radius=int(S * 0.225) - 8, outline=(255, 255, 255, 46), width=10)
    icon = Image.alpha_composite(icon, rim)

    # wordmark A2A
    font = find_font(int(S * 0.30))
    text_layer = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    draw_centered_text(text_layer, "A2A", font, int(S * 0.475), int(S * 0.445), (255, 255, 255, 255))

    # soft shadow under wordmark
    shadow = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    alpha = text_layer.getchannel("A")
    shadow.paste((4, 18, 48, 150), (0, 0), alpha)
    shadow = shadow.filter(ImageFilter.GaussianBlur(26))
    shadow = Image.composite(shadow, Image.new("RGBA", (S, S), (0, 0, 0, 0)), Image.new("L", (S, S), 255))
    # offset shadow down
    shifted = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    shifted.paste(shadow, (0, 26))
    icon = Image.alpha_composite(icon, shifted)
    icon = Image.alpha_composite(icon, text_layer)

    # verification badge (emerald circle + white check)
    badge = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    bd = ImageDraw.Draw(badge)
    cx, cy, r = int(S * 0.775), int(S * 0.755), int(S * 0.115)
    # badge shadow
    bsh = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    ImageDraw.Draw(bsh).ellipse((cx - r, cy - r + 18, cx + r, cy + r + 18), fill=(0, 20, 40, 110))
    bsh = bsh.filter(ImageFilter.GaussianBlur(22))
    icon = Image.alpha_composite(icon, bsh)
    # white ring + green fill
    bd.ellipse((cx - r, cy - r, cx + r, cy + r), fill=(255, 255, 255, 255))
    bd.ellipse((cx - r + 26, cy - r + 26, cx + r - 26, cy + r - 26), fill=(16, 185, 129, 255))
    # subtle top highlight on badge
    hl = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    ImageDraw.Draw(hl).ellipse((cx - r + 50, cy - r + 40, cx + r - 50, cy - 10), fill=(255, 255, 255, 34))
    hl = hl.filter(ImageFilter.GaussianBlur(18))
    # clip highlight to inner circle
    clip = Image.new("L", (S, S), 0)
    ImageDraw.Draw(clip).ellipse((cx - r + 26, cy - r + 26, cx + r - 26, cy + r - 26), fill=255)
    hl.putalpha(Image.composite(hl.getchannel("A"), Image.new("L", (S, S), 0), clip))
    badge = Image.alpha_composite(badge, hl)
    # checkmark
    chk = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    cd = ImageDraw.Draw(chk)
    pts = [(cx - int(r * 0.42), cy + int(r * 0.02)), (cx - int(r * 0.10), cy + int(r * 0.34)), (cx + int(r * 0.46), cy - int(r * 0.32))]
    width = int(r * 0.20)
    cd.line(pts, fill=(255, 255, 255, 255), width=width, joint="curve")
    for px, py in pts:
        cd.ellipse((px - width // 2, py - width // 2, px + width // 2, py + width // 2), fill=(255, 255, 255, 255))
    badge = Image.alpha_composite(badge, chk)
    icon = Image.alpha_composite(icon, badge)

    # small MCP pill bottom-left
    pill = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    pd = ImageDraw.Draw(pill)
    px0, py0, px1, py1 = int(S * 0.155), int(S * 0.705), int(S * 0.365), int(S * 0.805)
    pd.rounded_rectangle((px0, py0, px1, py1), radius=(py1 - py0) // 2, fill=(255, 255, 255, 42), outline=(255, 255, 255, 110), width=6)
    pfont = find_font(int(S * 0.062))
    draw_centered_text(pill, "MCP", pfont, (px0 + px1) // 2, (py0 + py1) // 2 - 2, (255, 255, 255, 235))
    icon = Image.alpha_composite(icon, pill)

    return icon.resize((OUT, OUT), Image.LANCZOS)


def main() -> None:
    BUILD.mkdir(parents=True, exist_ok=True)
    FRONTEND_PUBLIC.mkdir(parents=True, exist_ok=True)
    master = build_master()
    master.save(BUILD / "appicon.png", "PNG", optimize=True)
    master.save(FRONTEND_PUBLIC / "icon.png", "PNG", optimize=True)

    # Windows multi-resolution ICO
    ico_sizes = [(16, 16), (24, 24), (32, 32), (48, 48), (64, 64), (128, 128), (256, 256)]
    master.save(BUILD / "windows" / "icon.ico", format="ICO", sizes=ico_sizes)

    # macOS ICNS (Pillow supports writing ICNS on all platforms)
    try:
        master.save(BUILD / "darwin" / "iconfile.icns", format="ICNS")
        print("wrote build/darwin/iconfile.icns")
    except Exception as exc:  # pragma: no cover - depends on Pillow build
        print(f"skip ICNS: {exc}")
    print("wrote build/appicon.png, build/windows/icon.ico, frontend/public/icon.png")


if __name__ == "__main__":
    main()
