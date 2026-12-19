// Q11 脱敏工具：证据与交接明细「只读、按站点鉴权、Token/载具号脱敏、导出记审计」。
//
// 本版只做前端脱敏展示，不改变服务端返回（服务端仍返回原值）；
// 因此页面同时标注「前端脱敏」，避免把展示层当成传输层保护。

const SECRET_KEYS = /(token|secret|password|authorization|credential|apiKey)/i;
const LOAD_KEYS = /(loadid|loadno|loadcode|cargono|containerno|载具)/i;

// maskSecret 对令牌类值保留前后少量字符，其余以 * 替代。
export function maskSecret(value) {
  const s = String(value == null ? '' : value);
  if (!s) return '';
  if (s.length <= 8) return '****';
  return `${s.slice(0, 4)}${'*'.repeat(Math.min(8, s.length - 6))}${s.slice(-2)}`;
}

// maskLoadId 对载具号/箱号保留制式前缀（如 TTV7），流水部分脱敏。
export function maskLoadId(value) {
  const s = String(value == null ? '' : value);
  if (!s) return '';
  const idx = s.search(/[-/]/);
  if (idx > 0) return `${s.slice(0, idx + 1)}****`;
  if (s.length <= 4) return '****';
  return `${s.slice(0, 4)}****`;
}

// maskValue 按字段名判断脱敏方式（用于表格列与键值渲染）。
export function maskValue(key, value) {
  if (SECRET_KEYS.test(key)) return maskSecret(value);
  if (LOAD_KEYS.test(key)) return maskLoadId(value);
  return value;
}

// maskObject 深拷贝并脱敏对象中的敏感字段（证据/交接 JSON 展示与导出用）。
export function maskObject(input) {
  if (Array.isArray(input)) return input.map(maskObject);
  if (input && typeof input === 'object') {
    const out = {};
    Object.entries(input).forEach(([k, v]) => {
      if (v && typeof v === 'object') {
        out[k] = maskObject(v);
        return;
      }
      out[k] = maskValue(k, v);
    });
    return out;
  }
  return input;
}

// maskedFieldsOf 列出对象中被脱敏的字段名（页面据此提示「已脱敏字段」）。
export function maskedFieldsOf(input, prefix = '') {
  const found = [];
  const walk = (obj, p) => {
    if (Array.isArray(obj)) {
      obj.forEach((v) => walk(v, p));
      return;
    }
    if (!obj || typeof obj !== 'object') return;
    Object.entries(obj).forEach(([k, v]) => {
      const path = p ? `${p}.${k}` : k;
      if (v && typeof v === 'object') {
        walk(v, path);
        return;
      }
      if (SECRET_KEYS.test(k) || LOAD_KEYS.test(k)) found.push(path);
    });
  };
  walk(input, prefix);
  return [...new Set(found)];
}
