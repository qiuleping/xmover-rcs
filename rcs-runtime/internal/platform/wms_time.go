package platform

// WMS V2.13 报文时间格式：控制台预览与回传工作者必须使用同一实现，
// 保证预览的 ReqTime 就是 WMS 实际收到的值（UTC、无时区后缀）。

import "time"

// wmsReqTimeLayout 是 V2.13 ReqTime 的实际投递格式（最多 7 位小数秒，去尾零）。
const wmsReqTimeLayout = "2006-01-02T15:04:05.9999999"

// FormatWMSReqTime 把事件时间格式化为 V2.13 ReqTime（UTC、无 Z/偏移）。
func FormatWMSReqTime(t time.Time) string {
	return t.UTC().Format(wmsReqTimeLayout)
}
