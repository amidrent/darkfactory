import { createHash } from "node:crypto";
import { readdir, readFile, writeFile } from "node:fs/promises";
import { crc32, deflateSync } from "node:zlib";

function uint32(value) {
  const bytes = Buffer.alloc(4);
  bytes.writeUInt32BE(value);
  return bytes;
}

function chunk(type, data) {
  const payload = Buffer.concat([Buffer.from(type), data]);
  return Buffer.concat([uint32(data.length), payload, uint32(crc32(payload))]);
}

// Sample the three bands of public/icons/icon.svg in its 64-unit coordinate
// system. The right edge is a semicircle; the left edge has a 1:3 slope.
function inMark(x, y) {
  const dy = Math.abs(y - 32);
  return (
    (dy <= 4 || (dy >= 10 && dy <= 18)) &&
    x >= 20 - (y - 14) / 3 &&
    (x <= 35 || (x - 35) ** 2 + dy ** 2 <= 18 ** 2)
  );
}

function png(size, scale) {
  const rgb = [37, 88, 212];
  const pixels = Buffer.alloc((size * 3 + 1) * size);
  const unit = 64 / (size * scale);
  for (let y = 0; y < size; y++) {
    let pos = y * (size * 3 + 1) + 1; // each scanline starts with filter 0
    for (let x = 0; x < size; x++) {
      let coverage = 0;
      for (let j = 0; j < 4; j++) {
        for (let i = 0; i < 4; i++) {
          if (
            inMark(
              32 + (x - size / 2 + (i + 0.5) / 4) * unit,
              32 + (y - size / 2 + (j + 0.5) / 4) * unit,
            )
          )
            coverage++;
        }
      }
      for (const channel of rgb)
        pixels[pos++] = Math.round(channel + ((255 - channel) * coverage) / 16);
    }
  }
  return Buffer.concat([
    Buffer.from("89504e470d0a1a0a", "hex"),
    chunk("IHDR", Buffer.concat([uint32(size), uint32(size), Buffer.from([8, 2, 0, 0, 0])])),
    chunk("IDAT", deflateSync(pixels, { level: 9 })),
    chunk("IEND", Buffer.alloc(0)),
  ]);
}

for (const [name, size, scale] of [
  ["icon-192", 192, 1],
  ["icon-512", 512, 1],
  ["icon-maskable-512", 512, 0.8],
  ["apple-touch-icon", 180, 1],
]) {
  await writeFile(`dist/icons/${name}.png`, png(size, scale));
}

// Precache only this build, so a first visit already works offline. Never
// discover cache entries from API responses or from uncontrolled requests.
const files = [];
for (const dir of ["icons", "assets"]) {
  for (const file of (await readdir(`dist/${dir}`)).sort()) files.push(`/${dir}/${file}`);
}
const digest = createHash("sha256");
for (const path of ["/index.html", "/manifest.webmanifest", ...files]) {
  digest.update(path).update(await readFile(`dist${path}`));
}
const worker = await readFile("public/sw.js", "utf8");
await writeFile(
  "dist/sw.js",
  worker
    .replace("__REVISION__", digest.digest("hex").slice(0, 16))
    .replace("/* built files */", files.map((file) => JSON.stringify(file)).join(", ")),
);
// Keep the source checkout embeddable even before its first frontend build.
await writeFile("dist/.gitkeep", "");
