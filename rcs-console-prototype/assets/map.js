// 站点示意地图（SVG）。仅用于原型表达信息层级：地图/车道/工位/设施/车辆/冻结区。
// 真实产品应为 canvas 分层渲染并接入地图文档（MapDocument）。
import { MAP_MODEL } from './mock.js';
import { esc } from './ui.js';

const STATE_COLOR = {
  work: '#3ab6e8', idle: '#34d399', charging: '#a78bfa',
  error: '#f87171', offline: '#64748b', manual: '#fbbf24', transition: '#fbbf24',
};

function vehicleMarker(v) {
  const color = STATE_COLOR[v.agvState] || '#8497b8';
  const stale = v.stale ? 'stroke-dasharray="3 3"' : '';
  const taskRing = v.taskId ? `<circle r="12" fill="none" stroke="${color}" stroke-opacity="0.35" stroke-width="1"/>` : '';
  return `<g class="veh-marker" data-vehicle="${esc(v.vehicleId)}" transform="translate(${v.x},${v.y})">
    <circle r="13" fill="${color}" fill-opacity="0.10"/>
    ${taskRing}
    <circle class="core" r="6" fill="${color}" stroke="#0a1322" stroke-width="2" ${stale}/>
    <line x1="0" y1="0" x2="11" y2="0" stroke="${color}" stroke-width="2" transform="rotate(${v.heading || 0})"/>
    <text x="0" y="-16" text-anchor="middle">${esc(v.vehicleId.replace(/^(XQE201CE|XNA151-16|XQE201|XS1)-/, '$1-'))}</text>
  </g>`;
}

function facilityMarker(f, state) {
  const x = f.x; const y = f.y;
  const tone = state === 'unknown' || state === 'fault' ? '#f87171' : state === 'busy' || state === 'charging' ? '#fbbf24' : '#34d399';
  if (f.kind === 'gate') {
    return `<g class="facility" data-facility="${esc(f.id)}" transform="translate(${x},${y})">
      <rect x="-9" y="-10" width="4" height="20" fill="${tone}" opacity="0.8"/>
      <rect x="5" y="-10" width="4" height="20" fill="${tone}" opacity="0.8"/>
      <text x="0" y="22" text-anchor="middle">${esc(f.label)}</text>
    </g>`;
  }
  if (f.kind === 'lift') {
    return `<g class="facility" data-facility="${esc(f.id)}" transform="translate(${x},${y})">
      <rect x="-11" y="-11" width="22" height="22" rx="4" fill="${tone}" fill-opacity="0.16" stroke="${tone}" stroke-width="1.4"/>
      <text x="0" y="4" text-anchor="middle" font-size="11" fill="${tone}">⇅</text>
      <text x="0" y="23" text-anchor="middle">${esc(f.label)}</text>
    </g>`;
  }
  if (f.kind === 'charger') {
    return `<g class="facility" data-facility="${esc(f.id)}" transform="translate(${x},${y})">
      <circle r="9" fill="${tone}" fill-opacity="0.14" stroke="${tone}" stroke-width="1.3"/>
      <text x="0" y="3.5" text-anchor="middle" font-size="9" fill="${tone}">⚡</text>
      <text x="0" y="21" text-anchor="middle">${esc(f.label)}</text>
    </g>`;
  }
  return '';
}

export function renderSiteMap({ vehicles = [], facilityStates = [], alertOnly = false, height = 0, showZones = true } = {}) {
  const m = MAP_MODEL;
  const lanes = m.lanes.map((l) => `<line x1="${l.from[0]}" y1="${l.from[1]}" x2="${l.to[0]}" y2="${l.to[1]}"
      stroke="${l.cls === 'main' ? '#2a3f60' : '#22334d'}" stroke-width="${l.cls === 'main' ? 7 : 4}"
      stroke-linecap="round" opacity="${l.cls === 'main' ? 0.95 : 0.8}"/>`).join('');

  const racks = m.racks.map((r) => `<rect x="${r.x}" y="${r.y}" width="${r.w}" height="${r.h}" rx="3"
      fill="#152238" stroke="#1f3352" stroke-width="1"/>`).join('');

  const zones = showZones ? m.zones.map((z) => {
    const tone = z.tone === 'danger' ? 'rgba(248,113,113,0.08)' : 'rgba(167,139,250,0.06)';
    const stroke = z.tone === 'danger' ? 'rgba(248,113,113,0.55)' : 'rgba(167,139,250,0.4)';
    return `<g><rect x="${z.x}" y="${z.y}" width="${z.w}" height="${z.h}" rx="8" fill="${tone}"
        stroke="${stroke}" stroke-dasharray="${z.frozen ? '5 4' : '3 5'}" stroke-width="1.2"/>
      <text x="${z.x + 8}" y="${z.y + 16}" font-size="10" fill="${z.tone === 'danger' ? '#fca5a5' : '#c4b5fd'}">${esc(z.label)}</text></g>`;
  }).join('') : '';

  const stations = m.stations.map((s) => `<g class="facility" data-station="${esc(s.id)}">
      <rect x="${s.x - 4}" y="${s.y - 4}" width="8" height="8" rx="1.5" fill="${s.type === 'station' ? '#7dd3fc' : '#94a3b8'}"/>
      <text x="${s.x + 7}" y="${s.y + 3.5}" font-size="9.5" fill="#8ea0bd">${esc(s.label)}</text>
    </g>`).join('');

  const facs = m.facilities.map((mf) => {
    const st = facilityStates.find((x) => x.facilityId === mf.id);
    return facilityMarker(mf, st ? st.status : 'unknown');
  }).join('');
  const vehs = vehicles.map(vehicleMarker).join('');

  return `<div class="map-panel">
    <svg viewBox="0 0 1000 540" role="img" aria-label="站点示意地图" ${height ? `style="height:${height}px"` : ''}>
      <defs>
        <pattern id="grid" width="40" height="40" patternUnits="userSpaceOnUse">
          <path d="M40 0H0V40" fill="none" stroke="#101d31" stroke-width="1"/>
        </pattern>
        <linearGradient id="floorTint" x1="0" y1="0" x2="1" y2="1">
          <stop offset="0" stop-color="#0d1829"/><stop offset="1" stop-color="#0a1322"/>
        </linearGradient>
      </defs>
      <rect width="1000" height="540" fill="url(#floorTint)"/>
      <rect width="1000" height="540" fill="url(#grid)"/>
      <text x="24" y="32" font-size="12" fill="#4d6a92">F1 · 一层（A/B 区）</text>
      <text x="836" y="188" font-size="11" fill="#7e6bb8">F2 · 二层 B 区</text>
      ${zones}
      ${racks}
      ${lanes}
      ${stations}
      ${facs}
      ${vehs}
      <g opacity="0.5">
        <line x1="110" y1="500" x2="170" y2="500" stroke="#4d6a92" stroke-width="1"/>
        <text x="176" y="503" font-size="9.5" fill="#4d6a92">10 m</text>
      </g>
    </svg>
    <div class="map-legend">
      <span><i style="background:#3ab6e8"></i>执行中</span>
      <span><i style="background:#34d399"></i>空闲</span>
      <span><i style="background:#a78bfa"></i>充电</span>
      <span><i style="background:#f87171"></i>故障/离线</span>
      <span><i style="background:#fbbf24"></i>手动/过渡</span>
      <span>虚线描边 = 状态过期</span>
    </div>
  </div>`;
}

// 地图页的聚焦视图：突出某个对象与冲突组
export function renderMapFocus({ draft, issues = [], highlight = null } = {}) {
  const base = renderSiteMap({ vehicles: [], facilities: [], height: 0 });
  const markers = issues.map((iss, i) => {
    const pos = i === 0 ? [742, 214] : i === 1 ? [700, 262] : [880, 300];
    return `<g transform="translate(${pos[0]},${pos[1]})">
      <circle r="9" fill="rgba(248,113,113,0.18)" stroke="#f87171" stroke-width="1.4"/>
      <text x="0" y="3.5" text-anchor="middle" font-size="10" fill="#fca5a5">!</text>
      <text x="14" y="4" font-size="9.5" fill="#fca5a5">${esc(iss.code)}</text>
    </g>`;
  }).join('');
  return base.replace('</svg>', `${markers}</svg>`);
}
