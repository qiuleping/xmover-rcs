// Q11 脱敏工具（22 契约 §5.3）：服务端在 rcs-core 组装响应时脱敏，前端只展示。
//
// 规则口径：
//   - 凭据/令牌（leaseToken、confirmationToken、Authorization、password、secret、accessToken）
//     永不返回；前端遇到也只显示 ****，不落存储、不进 URL；
//   - 令牌引用（vehicleTokenRef）只保留末 4 位与指纹；
//   - 载具号（carrierNo/carrierNos）保留前 2 位与后 2 位，长度 ≤ 4 时全掩码；
//   - 业务键（taskId、externalTaskId、loadId、handoverId、commandId）不脱敏，对账必需。
//
// 本版接口未上线，用契约桩数据展示；脱敏仅作用于展示层，服务端上线后以响应为准。

const SECRET_KEYS = /^(authorization|password|secret|leasetoken|confirmationtoken|accesstoken|token)$/i;
const TOKEN_REF_KEYS = /(vehicletokenref|tokenref|tokenfingerprint)/i;
const CARRIER_KEYS = /^(carriernos?|carriercode|载具号?)$/i;

// maskCarrierNo 载具号：保留前 2 与后 2，中间 ****；长度 ≤ 4 全掩码。
export function maskCarrierNo(value) {
  const s = String(value == null ? '' : value);
  if (!s) return '';
  if (s.length <= 4) return '****';
  return `${s.slice(0, 2)}****${s.slice(-2)}`;
}

// maskTokenRef 令牌引用：只暴露末 4 位。
export function maskTokenRef(value) {
  const s = String(value == null ? '' : value);
  if (!s) return '';
  return `****${s.slice(-4)}`;
}

// maskSecret 凭据：永不展示原文。
export function maskSecret() {
  return '****';
}

// maskValue 按字段名选择脱敏规则。
export function maskValue(key, value) {
  if (SECRET_KEYS.test(key)) return maskSecret();
  if (TOKEN_REF_KEYS.test(key)) return maskTokenRef(value);
  if (CARRIER_KEYS.test(key)) return maskCarrierNo(value);
  return value;
}

// maskObject 深拷贝并脱敏对象中的敏感字段（契约桩报文展示用）。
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

// maskedFieldsOf 列出对象中被脱敏的字段路径（页面提示与服务端 maskedFields 对齐）。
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
      if (SECRET_KEYS.test(k) || TOKEN_REF_KEYS.test(k) || CARRIER_KEYS.test(k)) found.push(path);
    });
  };
  walk(input, prefix);
  return [...new Set(found)];
}
