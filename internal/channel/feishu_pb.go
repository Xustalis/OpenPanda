// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"encoding/binary"
	"fmt"
)

// feishuPBHeader maps Feishu WS pbbp2.Header (1: key, 2: value).
type feishuPBHeader struct {
	Key   string
	Value string
}

// feishuPBFrame maps Feishu WS pbbp2.Frame:
//
//	1: SeqID (uint64)
//	2: LogID (uint64)
//	3: service (int32)
//	4: method (int32)  — 0=control/ping, 1=data/event
//	5: headers (repeated Header)
//	6: payloadEncoding (string)
//	7: payloadType (string)
//	8: payload (bytes)
//	9: LogIDNew (string)
type feishuPBFrame struct {
	SeqID           uint64
	LogID           uint64
	Service         int32
	Method          int32
	Headers         []feishuPBHeader
	PayloadEncoding string
	PayloadType     string
	Payload         []byte
	LogIDNew        string
}

func (f *feishuPBFrame) HeaderValue(key string) string {
	for _, h := range f.Headers {
		if h.Key == key {
			return h.Value
		}
	}
	return ""
}

func appendVarintField(dst []byte, fieldNum int, v uint64) []byte {
	dst = binary.AppendUvarint(dst, uint64(fieldNum<<3))
	return binary.AppendUvarint(dst, v)
}

func appendBytesField(dst []byte, fieldNum int, b []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(fieldNum<<3)|2)
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}

func (f *feishuPBFrame) Marshal() []byte {
	var out []byte
	if f.SeqID != 0 {
		out = appendVarintField(out, 1, f.SeqID)
	}
	if f.LogID != 0 {
		out = appendVarintField(out, 2, f.LogID)
	}
	if f.Service != 0 {
		out = appendVarintField(out, 3, uint64(f.Service))
	}
	if f.Method != 0 {
		out = appendVarintField(out, 4, uint64(f.Method))
	}
	for _, h := range f.Headers {
		var hb []byte
		if h.Key != "" {
			hb = appendBytesField(hb, 1, []byte(h.Key))
		}
		if h.Value != "" {
			hb = appendBytesField(hb, 2, []byte(h.Value))
		}
		out = appendBytesField(out, 5, hb)
	}
	if f.PayloadEncoding != "" {
		out = appendBytesField(out, 6, []byte(f.PayloadEncoding))
	}
	if f.PayloadType != "" {
		out = appendBytesField(out, 7, []byte(f.PayloadType))
	}
	if len(f.Payload) > 0 {
		out = appendBytesField(out, 8, f.Payload)
	}
	if f.LogIDNew != "" {
		out = appendBytesField(out, 9, []byte(f.LogIDNew))
	}
	return out
}

func unmarshalFeishuPBFrame(raw []byte) (feishuPBFrame, error) {
	var f feishuPBFrame
	i := 0
	for i < len(raw) {
		tag, n := binary.Uvarint(raw[i:])
		if n <= 0 {
			return f, fmt.Errorf("feishu pb: invalid tag at %d", i)
		}
		i += n
		fieldNum := int(tag >> 3)
		wireType := int(tag & 7)
		switch wireType {
		case 0: // varint
			v, vn := binary.Uvarint(raw[i:])
			if vn <= 0 {
				return f, fmt.Errorf("feishu pb: invalid varint at %d", i)
			}
			i += vn
			switch fieldNum {
			case 1:
				f.SeqID = v
			case 2:
				f.LogID = v
			case 3:
				f.Service = int32(v)
			case 4:
				f.Method = int32(v)
			}
		case 2: // length-delimited
			ln, lnN := binary.Uvarint(raw[i:])
			if lnN <= 0 || ln > uint64(len(raw)-(i+lnN)) {
				return f, fmt.Errorf("feishu pb: invalid length at %d", i)
			}
			i += lnN
			chunk := raw[i : i+int(ln)]
			i += int(ln)
			switch fieldNum {
			case 5:
				h, err := unmarshalFeishuPBHeader(chunk)
				if err == nil {
					f.Headers = append(f.Headers, h)
				}
			case 6:
				f.PayloadEncoding = string(chunk)
			case 7:
				f.PayloadType = string(chunk)
			case 8:
				f.Payload = append([]byte(nil), chunk...)
			case 9:
				f.LogIDNew = string(chunk)
			}
		case 1: // 64-bit fixed
			if i+8 > len(raw) {
				return f, fmt.Errorf("feishu pb: truncated fixed64")
			}
			i += 8
		case 5: // 32-bit fixed
			if i+4 > len(raw) {
				return f, fmt.Errorf("feishu pb: truncated fixed32")
			}
			i += 4
		default:
			return f, fmt.Errorf("feishu pb: unsupported wire type %d", wireType)
		}
	}
	return f, nil
}

func unmarshalFeishuPBHeader(raw []byte) (feishuPBHeader, error) {
	var h feishuPBHeader
	i := 0
	for i < len(raw) {
		tag, n := binary.Uvarint(raw[i:])
		if n <= 0 {
			return h, fmt.Errorf("feishu pb header: bad tag")
		}
		i += n
		fieldNum := int(tag >> 3)
		wireType := int(tag & 7)
		if wireType != 2 {
			return h, fmt.Errorf("feishu pb header: unexpected wire type %d", wireType)
		}
		ln, lnN := binary.Uvarint(raw[i:])
		if lnN <= 0 || ln > uint64(len(raw)-(i+lnN)) {
			return h, fmt.Errorf("feishu pb header: bad len")
		}
		i += lnN
		val := string(raw[i : i+int(ln)])
		i += int(ln)
		if fieldNum == 1 {
			h.Key = val
		} else if fieldNum == 2 {
			h.Value = val
		}
	}
	return h, nil
}
