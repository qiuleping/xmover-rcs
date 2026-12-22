package modbus

// Modbus TCP 协议层单测（D12-P2）：以 24WCS §3.3 的报文夹具逐字节校验帧编解码，
// 并覆盖 MBAP/关联/字数/异常码/越界等失败分支。测试不建立网络连接。

import (
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
)

// mustHex 把带空格的十六进制串解码为字节，失败即终止。
func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatalf("测试夹具 %q 不是合法十六进制: %v", s, err)
	}
	return raw
}

// hexString 输出小写、无空格的十六进制，便于与夹具逐字节比对。
func hexString(raw []byte) string { return hex.EncodeToString(raw) }

// encoder 是请求的公共编码与关联期望接口。
type encoder interface {
	Encode() ([]byte, error)
	Expect() Expectation
}

// TestFrameFixtures 逐一复现 24WCS §3.3 的 11 条报文：请求字节完全一致，
// 响应解析与关联校验通过，异常响应转换为 ExceptionError。
func TestFrameFixtures(t *testing.T) {
	cases := []struct {
		name          string
		req           encoder
		wantRequest   string
		response      string
		wantValues    []uint16
		wantException ExceptionCode
	}{
		{
			name:        "门1读状态和命令",
			req:         ReadHolding{TransactionID: 1, UnitID: 1, Start: 0x001A, Quantity: 2},
			wantRequest: "00 01 00 00 00 06 01 03 00 1A 00 02",
			response:    "00 01 00 00 00 07 01 03 04 00 04 00 01",
			wantValues:  []uint16{0x0004, 0x0001},
		},
		{
			name:        "门1开门 FC06",
			req:         WriteSingle{TransactionID: 2, UnitID: 1, Address: 0x001B, Value: CmdBit0},
			wantRequest: "00 02 00 00 00 06 01 06 00 1B 00 01",
			response:    "00 02 00 00 00 06 01 06 00 1B 00 01",
			wantValues:  []uint16{CmdBit0},
		},
		{
			name:        "门1关门 FC06",
			req:         WriteSingle{TransactionID: 3, UnitID: 1, Address: 0x001B, Value: CmdBit1},
			wantRequest: "00 03 00 00 00 06 01 06 00 1B 00 02",
			response:    "00 03 00 00 00 06 01 06 00 1B 00 02",
			wantValues:  []uint16{CmdBit1},
		},
		{
			name:        "RemoteIO 写开门 FC16",
			req:         WriteMultiple{TransactionID: 4, UnitID: 1, Start: RemoteIOOutputStart, Values: []uint16{1, 0}},
			wantRequest: "00 04 00 00 00 0B 01 10 30 08 00 02 04 00 01 00 00",
			response:    "00 04 00 00 00 06 01 10 30 08 00 02",
		},
		{
			name:        "电梯1读5字",
			req:         ReadHolding{TransactionID: 5, UnitID: 1, Start: 0x0001, Quantity: 5},
			wantRequest: "00 05 00 00 00 06 01 03 00 01 00 05",
			response:    "00 05 00 00 00 0D 01 03 0A 00 24 00 01 00 00 00 01 00 01",
			wantValues:  []uint16{0x0024, 0x0001, 0x0000, 0x0001, 0x0001},
		},
		{
			name:        "电梯1写目标层3",
			req:         WriteSingle{TransactionID: 6, UnitID: 1, Address: 0x0005, Value: 3},
			wantRequest: "00 06 00 00 00 06 01 06 00 05 00 03",
			response:    "00 06 00 00 00 06 01 06 00 05 00 03",
			wantValues:  []uint16{3},
		},
		{
			name:        "输送线1取货 FC16",
			req:         WriteMultiple{TransactionID: 7, UnitID: 1, Start: 0x003C, Values: []uint16{CmdBit0}},
			wantRequest: "00 07 00 00 00 09 01 10 00 3C 00 01 02 00 01",
			response:    "00 07 00 00 00 06 01 10 00 3C 00 01",
		},
		{
			name:        "输送线1读许可",
			req:         ReadHolding{TransactionID: 8, UnitID: 1, Start: 0x003B, Quantity: 2},
			wantRequest: "00 08 00 00 00 06 01 03 00 3B 00 02",
			response:    "00 08 00 00 00 07 01 03 04 00 02 00 01",
			wantValues:  []uint16{0x0002, 0x0001},
		},
		{
			name:        "提升机1读取",
			req:         ReadHolding{TransactionID: 9, UnitID: 1, Start: 0x006D, Quantity: 5},
			wantRequest: "00 09 00 00 00 06 01 03 00 6D 00 05",
			response:    "00 09 00 00 00 0D 01 03 0A 00 06 00 03 00 01 00 03 00 03",
			wantValues:  []uint16{0x0006, 0x0003, 0x0001, 0x0003, 0x0003},
		},
		{
			name:        "提升机1写放货",
			req:         WriteSingle{TransactionID: 10, UnitID: 1, Address: 0x006F, Value: CmdBit3},
			wantRequest: "00 0A 00 00 00 06 01 06 00 6F 00 08",
			response:    "00 0A 00 00 00 06 01 06 00 6F 00 08",
			wantValues:  []uint16{CmdBit3},
		},
		{
			name:          "PLC 异常反馈",
			req:           ReadHolding{TransactionID: 11, UnitID: 1, Start: 0x001A, Quantity: 2},
			wantRequest:   "00 0B 00 00 00 06 01 03 00 1A 00 02",
			response:      "00 0B 00 00 00 03 01 83 02",
			wantException: ExcIllegalDataAddress,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.req.Encode()
			if err != nil {
				t.Fatalf("编码失败: %v", err)
			}
			if want := hexString(mustHex(t, tc.wantRequest)); hexString(got) != want {
				t.Fatalf("请求帧不符\n得到 %s\n期望 %s", hexString(got), want)
			}
			resp, err := DecodeResponse(mustHex(t, tc.response))
			if err != nil {
				t.Fatalf("解析响应失败: %v", err)
			}
			err = resp.Check(tc.req.Expect())
			if tc.wantException != 0 {
				var exc *ExceptionError
				if !errors.As(err, &exc) {
					t.Fatalf("期望异常码 %s，得到 %v", tc.wantException, err)
				}
				if exc.Code != tc.wantException {
					t.Fatalf("异常码 %s，期望 %s", exc.Code, tc.wantException)
				}
				if !errors.Is(err, ErrExceptionResponse) {
					t.Fatalf("异常错误未包装 ErrExceptionResponse: %v", err)
				}
				if exc.Error() == "" {
					t.Fatalf("异常错误缺少说明文字")
				}
				return
			}
			if err != nil {
				t.Fatalf("响应关联校验失败: %v", err)
			}
			if tc.wantValues != nil && !slices.Equal(resp.Values, tc.wantValues) {
				t.Fatalf("寄存器值 %v，期望 %v", resp.Values, tc.wantValues)
			}
		})
	}
}

// TestDecodeRejectsBadFrames 覆盖坏帧分支：短帧、协议号、长度、多余字节、
// 未启用功能码、未知异常码、FC03 字节数为奇数或与 PDU 不符、FC16 响应长度不符。
func TestDecodeRejectsBadFrames(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want error
	}{
		{"短于 MBAP+功能码", "00 01 00 00 00 06 01", ErrShortFrame},
		{"协议号非 0", "00 01 00 01 00 06 01 03 00 1A 00 02", ErrProtocolID},
		{"长度字段小于实际", "00 01 00 00 00 07 01 03 00 1A 00 02", ErrLengthMismatch},
		{"长度字段大于实际", "00 01 00 00 00 05 01 03 00 1A 00 02", ErrLengthMismatch},
		{"尾部多余字节", "00 01 00 00 00 06 01 03 00 1A 00 02 00", ErrLengthMismatch},
		{"未启用功能码 FC04", "00 01 00 00 00 06 01 04 00 1A 00 02", ErrUnsupportedFunction},
		{"未启用功能码 FC01", "00 01 00 00 00 06 01 01 00 1A 00 02", ErrUnsupportedFunction},
		{"未知异常码", "00 0B 00 00 00 03 01 83 0F", ErrBadExceptionCode},
		{"异常响应多字节", "00 0B 00 00 00 04 01 83 02 00", ErrLengthMismatch},
		{"FC03 字节数为奇数", "00 01 00 00 00 06 01 03 03 00 1A 00", ErrByteCount},
		{"FC03 字节数与 PDU 不符", "00 01 00 00 00 05 01 03 04 00 1A", ErrByteCount},
		{"FC16 响应长度不符", "00 04 00 00 00 05 01 10 30 08 00", ErrLengthMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeResponse(mustHex(t, tc.raw)); !errors.Is(err, tc.want) {
				t.Fatalf("得到 %v，期望 %v", err, tc.want)
			}
		})
	}
}

// TestResponseCheckMismatch 覆盖关联失败：事务号、unitId、功能码、多/少寄存器、
// 写入回显地址与字数不符，均不得判为成功。
func TestResponseCheckMismatch(t *testing.T) {
	readResp := func(t *testing.T, raw string) Response {
		t.Helper()
		resp, err := DecodeResponse(mustHex(t, raw))
		if err != nil {
			t.Fatalf("前置响应解析失败: %v", err)
		}
		return resp
	}
	t.Run("事务号不匹配", func(t *testing.T) {
		resp := readResp(t, "00 01 00 00 00 07 01 03 04 00 04 00 01")
		exp := ReadHolding{TransactionID: 2, UnitID: 1, Start: 0x001A, Quantity: 2}.Expect()
		if err := resp.Check(exp); !errors.Is(err, ErrTransactionMismatch) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("unitId 不匹配", func(t *testing.T) {
		resp := readResp(t, "00 01 00 00 00 07 02 03 04 00 04 00 01")
		exp := ReadHolding{TransactionID: 1, UnitID: 1, Start: 0x001A, Quantity: 2}.Expect()
		if err := resp.Check(exp); !errors.Is(err, ErrUnitIDMismatch) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("功能码不匹配", func(t *testing.T) {
		resp := readResp(t, "00 01 00 00 00 07 01 03 04 00 04 00 01")
		exp := WriteSingle{TransactionID: 1, UnitID: 1, Address: 0x001A, Value: 1}.Expect()
		if err := resp.Check(exp); !errors.Is(err, ErrFunctionMismatch) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("少寄存器", func(t *testing.T) {
		resp := readResp(t, "00 01 00 00 00 07 01 03 04 00 04 00 01")
		exp := ReadHolding{TransactionID: 1, UnitID: 1, Start: 0x001A, Quantity: 3}.Expect()
		if err := resp.Check(exp); !errors.Is(err, ErrRegisterCount) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("多寄存器", func(t *testing.T) {
		resp := readResp(t, "00 01 00 00 00 07 01 03 04 00 04 00 01")
		exp := ReadHolding{TransactionID: 1, UnitID: 1, Start: 0x001A, Quantity: 1}.Expect()
		if err := resp.Check(exp); !errors.Is(err, ErrRegisterCount) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("FC06 回显地址不符", func(t *testing.T) {
		resp := readResp(t, "00 02 00 00 00 06 01 06 00 1C 00 01")
		exp := WriteSingle{TransactionID: 2, UnitID: 1, Address: 0x001B, Value: 1}.Expect()
		if err := resp.Check(exp); !errors.Is(err, ErrEchoMismatch) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("FC16 回显字数不符", func(t *testing.T) {
		resp := readResp(t, "00 04 00 00 00 06 01 10 30 08 00 01")
		exp := WriteMultiple{TransactionID: 4, UnitID: 1,
			Start: RemoteIOOutputStart, Values: []uint16{1, 0}}.Expect()
		if err := resp.Check(exp); !errors.Is(err, ErrEchoMismatch) {
			t.Fatalf("得到 %v", err)
		}
	})
}

// TestRequestFunction 校验三类请求声明的功能码与已冻结 profile 一致。
func TestRequestFunction(t *testing.T) {
	cases := []struct {
		req  interface{ Function() uint8 }
		want uint8
	}{
		{ReadHolding{}, FCReadHoldingRegisters},
		{WriteSingle{}, FCWriteSingleRegister},
		{WriteMultiple{}, FCWriteMultipleRegisters},
	}
	for _, tc := range cases {
		if got := tc.req.Function(); got != tc.want {
			t.Fatalf("功能码 0x%02X，期望 0x%02X", got, tc.want)
		}
	}
}

// TestADUEncodeGuards 覆盖直接构造 ADU 的边界：协议号非 0、空 PDU、超长 PDU。
func TestADUEncodeGuards(t *testing.T) {
	cases := []struct {
		name string
		adu  ADU
		want error
	}{
		{"协议号非 0", ADU{Header: Header{ProtocolID: 1}, PDU: []byte{FCReadHoldingRegisters}}, ErrProtocolID},
		{"空 PDU", ADU{}, ErrShortFrame},
		{"超长 PDU", ADU{PDU: make([]byte, maxPDU+1)}, ErrLengthMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.adu.Encode(); !errors.Is(err, tc.want) {
				t.Fatalf("得到 %v，期望 %v", err, tc.want)
			}
		})
	}
}

// TestEncodeValidation 覆盖请求侧校验：读取 0/126 字、地址跨界、写入 0/124 字，
// 均须在发送前拒绝（零网络写）。
func TestEncodeValidation(t *testing.T) {
	manyValues := make([]uint16, 124)
	cases := []struct {
		name string
		req  encoder
		want error
	}{
		{"读取 0 字", ReadHolding{Start: 0x001A, Quantity: 0}, ErrQuantityRange},
		{"读取 126 字", ReadHolding{Start: 0x001A, Quantity: 126}, ErrQuantityRange},
		{"读取越出地址空间", ReadHolding{Start: 0xFFFF, Quantity: 2}, ErrAddressRange},
		{"写入 0 字", WriteMultiple{Start: 0x3008}, ErrQuantityRange},
		{"写入 124 字", WriteMultiple{Start: 0x3008, Values: manyValues}, ErrQuantityRange},
		{"写入越出地址空间", WriteMultiple{Start: 0xFFFF, Values: []uint16{1, 2}}, ErrAddressRange},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.req.Encode(); !errors.Is(err, tc.want) {
				t.Fatalf("得到 %v，期望 %v", err, tc.want)
			}
		})
	}
	t.Run("读取 125 字上界可用", func(t *testing.T) {
		if _, err := (ReadHolding{Start: 0x0000, Quantity: MaxReadRegisters}).Encode(); err != nil {
			t.Fatalf("125 字应可编码: %v", err)
		}
	})
	t.Run("写入 123 字上界可用", func(t *testing.T) {
		values := make([]uint16, MaxWriteRegisters)
		if _, err := (WriteMultiple{Start: 0x0000, Values: values}).Encode(); err != nil {
			t.Fatalf("123 字应可编码: %v", err)
		}
	})
	t.Run("非 1 unitId 可编码", func(t *testing.T) {
		raw, err := (ReadHolding{TransactionID: 7, UnitID: 9, Start: 0x001A, Quantity: 2}).Encode()
		if err != nil {
			t.Fatalf("编码失败: %v", err)
		}
		if got := hexString(raw); got != "0007000000060903001a0002" {
			t.Fatalf("unitId 未按原值编码: %s", got)
		}
	})
}
