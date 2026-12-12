package server

import (
	"encoding/json"

	"traework2api/internal/jsonscan"
)

// jsonScanMinBytes 低于这个长度直接 encoding/json：小 body 上字节扫描的优势抵不过
// 多一次「字段名比较 + 类型判定」的开销，而且短请求本来就是绝大多数。
const jsonScanMinBytes = 4096

// peekChatRequest 解出 chatRequest 要用的四个顶层字段（stream / model /
// max_context / tools 的声明数）。
//
// 为什么要有快路径：聊天请求的 body 里装着整个会话历史，MB 级很常见，而网关自己只用
// 这四个字段。jsonscan 只扫顶层、不建树（1.6MB 实测 0.9ms vs 7.9ms，快 8.8×，
// 分配也不随历史长度增长）。
//
// 语义一律以 encoding/json 为准：body 语法不合、或某个字段类型不对（比如
// `"stream":"true"`），立刻整体回退，结果与旧代码逐字节一致。快路径只负责快。
func peekChatRequest(body []byte) chatRequest {
	var peek chatRequest
	if len(body) < jsonScanMinBytes {
		_ = json.Unmarshal(body, &peek)
		return peek
	}
	fields, err := jsonscan.Peek(body, "stream", "model", "max_context", "tools")
	if err != nil {
		_ = json.Unmarshal(body, &peek)
		return peek
	}
	if raw, ok := fields["stream"]; ok {
		v, ok := jsonscan.Bool(raw)
		if !ok {
			_ = json.Unmarshal(body, &peek)
			return peek
		}
		peek.Stream = v
	}
	if raw, ok := fields["model"]; ok {
		v, ok := jsonscan.Str(raw)
		if !ok {
			_ = json.Unmarshal(body, &peek)
			return peek
		}
		peek.Model = v
	}
	if raw, ok := fields["max_context"]; ok {
		v, ok := jsonscan.Bool(raw)
		if !ok {
			_ = json.Unmarshal(body, &peek)
			return peek
		}
		peek.MaxContext = v
	}
	if raw, ok := fields["tools"]; ok {
		n, ok := jsonscan.ArrayLen(raw)
		if !ok {
			_ = json.Unmarshal(body, &peek)
			return peek
		}
		// 下游只数个数（面板「工具」列），所以只占 n 个空槽，不复制工具体本身。
		peek.Tools = make([]json.RawMessage, n)
	}
	return peek
}
