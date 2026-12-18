/** 触发浏览器下载 JSON（导出产物与本地备份共用，不依赖后端可用性）。 */
export function downloadJson(fileName: string, data: unknown): void {
  const text = JSON.stringify(data, null, 2)
  const blob = new Blob([text], { type: 'application/json' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = fileName
  link.click()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}
