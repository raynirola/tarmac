// Generated product art: a deterministic SVG per product, so the catalog needs no image files.
// The same name always draws the same picture; the category picks the motif.

function hash(str) {
  let h = 2166136261;
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

function rng(seed) {
  let s = seed || 1;
  return () => {
    s ^= s << 13;
    s ^= s >>> 17;
    s ^= s << 5;
    return ((s >>> 0) % 10000) / 10000;
  };
}

const motifs = {
  apparel: (c) =>
    `<path d="M150 95 l40-25 h20 a30 18 0 0 0 60 0 h20 l40 25 -22 45 -28-12 v110 h-140 v-110 l-28 12 z" fill="${c}" opacity=".92"/>`,
  home: (c) =>
    `<rect x="150" y="110" width="100" height="120" rx="14" fill="${c}" opacity=".92"/><path d="M250 135 h18 a28 28 0 0 1 0 56 h-18" fill="none" stroke="${c}" stroke-width="14" opacity=".92"/>`,
  outdoors: (c) =>
    `<path d="M80 240 l90-130 50 70 30-40 70 100 z" fill="${c}" opacity=".92"/><circle cx="290" cy="95" r="22" fill="#fff" opacity=".8"/>`,
  stationery: (c) =>
    `<rect x="140" y="75" width="120" height="160" rx="8" fill="${c}" opacity=".92"/><rect x="140" y="75" width="18" height="160" fill="#000" opacity=".15"/><path d="M180 115 h60 M180 135 h60 M180 155 h40" stroke="#fff" stroke-width="6" opacity=".7"/>`,
  kitchen: (c) =>
    `<path d="M120 200 L280 100 q14 -6 8 10 L170 215 z" fill="#fff" opacity=".85"/><rect x="100" y="198" width="70" height="22" rx="8" transform="rotate(-32 135 209)" fill="${c}"/>`,
};

function productSvg(product) {
  const seed = hash(`${product.name}|${product.category}`);
  const r = rng(seed);
  // Stay in Acme's blue family (hue 200-250) with varied lightness so cards differ.
  const hue = 200 + Math.floor(r() * 50);
  const bg1 = `hsl(${hue} 85% ${55 + Math.floor(r() * 12)}%)`;
  const bg2 = `hsl(${(hue + 30) % 360} 80% ${30 + Math.floor(r() * 12)}%)`;
  const fg = `hsl(${(hue + 160) % 360} 90% 65%)`;
  let blobs = "";
  for (let i = 0; i < 4; i++) {
    const cx = Math.floor(r() * 400);
    const cy = Math.floor(r() * 300);
    const rad = 30 + Math.floor(r() * 90);
    blobs += `<circle cx="${cx}" cy="${cy}" r="${rad}" fill="#fff" opacity="${(0.05 + r() * 0.1).toFixed(2)}"/>`;
  }
  const motif = motifs[String(product.category || "").toLowerCase()];
  const initials = String(product.name || "?")
    .split(/\s+/)
    .filter(Boolean)
    .slice(0, 2)
    .map((w) => w[0].toUpperCase())
    .join("")
    .replace(/[^A-Z0-9]/g, "");
  const center = motif
    ? motif(fg)
    : `<text x="200" y="185" text-anchor="middle" font-family="system-ui,sans-serif" font-size="110" font-weight="700" fill="#fff" opacity=".9">${initials || "?"}</text>`;
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 400 300" role="img">
<defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="${bg1}"/><stop offset="1" stop-color="${bg2}"/></linearGradient></defs>
<rect width="400" height="300" fill="url(#g)"/>${blobs}${center}
</svg>`;
}

module.exports = { productSvg };
