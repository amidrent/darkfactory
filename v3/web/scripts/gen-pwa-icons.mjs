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

// The source deliberately uses only round polylines and discs. Read their
// coordinates from the same SVG the shell uses, without a native SVG renderer.
const svg = await readFile("public/icons/icon.svg", "utf8");
function required(pattern, field) {
  const match = svg.match(pattern);
  if (!match) throw new Error(`Invalid public/icons/icon.svg: expected ${field}`);
  return match.slice(1);
}
const [left, top, width, height] = required(
  /viewBox="(-?\d+) (-?\d+) (\d+) (\d+)"/,
  "an integer viewBox",
).map(Number);
const centerX = left + width / 2;
const centerY = top + height / 2;
const [tile] = required(/<rect [^>]*fill="#([a-f\d]{6})"/i, "a six-digit hex rect fill");
const [stroke] = required(/stroke-width="(\d+(?:\.\d+)?)"/, "a numeric stroke-width");
const rgb = Buffer.from(tile, "hex");
const radius = Number(stroke) / 2;
const nodes = [...svg.matchAll(/<circle cx="([\d.]+)" cy="([\d.]+)" r="([\d.]+)"/g)].map(
  ([, x, y, r]) => ({ x: Number(x), y: Number(y), r: Number(r) }),
);
const edges = [];
for (const [, points] of svg.matchAll(/<polyline points="([\d., ]+)"/g)) {
  const vertices = points
    .trim()
    .split(/\s+/)
    .map((pair) => pair.split(",").map(Number));
  for (let i = 1; i < vertices.length; i++) {
    const [x, y] = vertices[i - 1];
    const dx = vertices[i][0] - x;
    const dy = vertices[i][1] - y;
    edges.push({ x, y, dx, dy, lengthSquared: dx * dx + dy * dy });
  }
}
if (
  width !== height ||
  nodes.length !== 3 ||
  edges.length !== 6 ||
  !svg.includes('fill="#ffffff"') ||
  !svg.includes('stroke="#ffffff"')
) {
  throw new Error("Expected the square L1 DAG with three nodes and six white segments");
}

function inMark(x, y) {
  for (const node of nodes) {
    if ((x - node.x) ** 2 + (y - node.y) ** 2 <= node.r ** 2) return true;
  }
  // Distance to a finite segment gives round caps and joins at both ends.
  for (const edge of edges) {
    const u = x - edge.x;
    const v = y - edge.y;
    const t = Math.max(0, Math.min(1, (u * edge.dx + v * edge.dy) / edge.lengthSquared));
    if ((u - t * edge.dx) ** 2 + (v - t * edge.dy) ** 2 <= radius ** 2) return true;
  }
  return false;
}

function png(size, maskable) {
  const pixels = Buffer.alloc((size * 3 + 1) * size);
  const unit = width / (size * (maskable ? 0.8 : 1));
  for (let y = 0; y < size; y++) {
    let pos = y * (size * 3 + 1) + 1; // each scanline starts with filter 0
    for (let x = 0; x < size; x++) {
      let coverage = 0;
      for (let j = 0; j < 4; j++) {
        for (let i = 0; i < 4; i++) {
          if (
            inMark(
              centerX + (x - size / 2 + (i + 0.5) / 4) * unit,
              centerY + (y - size / 2 + (j + 0.5) / 4) * unit,
            )
          )
            coverage++;
        }
      }
      // Include antialiased pixels when checking the manifest's safe circle.
      if (maskable && coverage && Math.hypot(x + 0.5 - size / 2, y + 0.5 - size / 2) > 0.4 * size)
        throw new Error("L1 mark exceeds the maskable icon safe zone");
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

for (const [name, size, maskable] of [
  ["icon-192", 192, false],
  ["icon-512", 512, false],
  ["icon-maskable-512", 512, true],
  ["apple-touch-icon", 180, false],
]) {
  await writeFile(`dist/icons/${name}.png`, png(size, maskable));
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
