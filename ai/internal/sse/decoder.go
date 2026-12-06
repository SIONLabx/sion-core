// SSE 帧解码，不解释模型内容。

package sse

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
)

// DefaultMaxFrameBytes 是默认允许的单行及单帧最大原始字节数（16 MiB）。
const DefaultMaxFrameBytes = 16 << 20

const (
	// scratchHeadroom 预留 3 字节回退槽位，供流起始 UTF-8 BOM 探测不匹配时无损退回已读字节。
	scratchHeadroom = 3
	scratchBufSize  = 4096
	maxEmptyReads   = 100
)

// ErrFrameTooLarge 表示单行长度或同一帧内非注释字段行的累计字节数超过了配置上限。
var ErrFrameTooLarge = errors.New("sse: frame exceeds max size limit")

// Frame 表示从字节流还原出的单个完整 SSE 帧。
// 本类型不解析 JSON，也不解释具体模型协议的终止标记（如 [DONE]）。
type Frame struct {
	Event string
	Data  string
	ID    string
}

// Options 配置 SSE 解码器的读取保护上限。
type Options struct {
	// MaxFrameBytes 限制单行原始字节数以及同一帧内所有非注释字段行的累计原始字节数（均不含行尾换行符）。
	// 0 表示使用 DefaultMaxFrameBytes；负数会在构造期返回错误。
	MaxFrameBytes int
}

// Decoder 从 io.Reader 按拉取方式逐个读取完整 SSE 帧。
// Decoder 只读取底层流，不负责关闭（关闭所有权属于上层 Stream.Close）。
type Decoder struct {
	r             io.Reader
	maxFrameBytes int
	scratch       [scratchHeadroom + scratchBufSize]byte
	rPos          int
	wPos          int
	lineBuf       []byte
	readErr       error
	bomDone       bool
	eof           bool
	err           error
}

// NewDecoder 使用默认字节上限（16 MiB）创建 SSE 解码器。
func NewDecoder(r io.Reader) (*Decoder, error) {
	return NewDecoderWithOptions(r, Options{})
}

// NewDecoderWithOptions 使用指定配置创建 SSE 解码器，并在构造期校验参数合法性。
func NewDecoderWithOptions(r io.Reader, opts Options) (*Decoder, error) {
	if r == nil {
		return nil, errors.New("sse: reader must not be nil")
	}
	if opts.MaxFrameBytes < 0 {
		return nil, fmt.Errorf("sse: max frame bytes must be >= 0, got %d", opts.MaxFrameBytes)
	}
	limit := opts.MaxFrameBytes
	if limit == 0 {
		limit = DefaultMaxFrameBytes
	}
	return &Decoder{
		r:             r,
		maxFrameBytes: limit,
		rPos:          scratchHeadroom,
		wPos:          scratchHeadroom,
	}, nil
}

// fill 在当前未消费缓冲耗尽时从底层 io.Reader 读取新字节。
// 遵循标准库 io.Reader 契约：若同次 Read 同时返回 n > 0 与非 EOF 错误，先消费已读字节，下一次填充再返回该错误。
func (d *Decoder) fill() error {
	if d.rPos < d.wPos {
		return nil
	}
	if d.readErr != nil {
		err := d.readErr
		d.readErr = nil
		return err
	}
	if d.eof {
		return io.EOF
	}
	for range maxEmptyReads {
		n, err := d.r.Read(d.scratch[scratchHeadroom:])
		if n > 0 {
			d.rPos = scratchHeadroom
			d.wPos = scratchHeadroom + n
			if errors.Is(err, io.EOF) {
				d.eof = true
			} else if err != nil {
				d.readErr = err
			}
			return nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				d.eof = true
				return io.EOF
			}
			return err
		}
	}
	return io.ErrNoProgress
}

// consumeBOM 在流最开头检查并剥离可选的 3 字节 UTF-8 BOM（0xEF 0xBB 0xBF）。
// 若开头不足 3 字节或前缀不匹配 BOM，已读字节会原地退回 scratch 头部，不丢失任何内容。
func (d *Decoder) consumeBOM() error {
	if d.bomDone {
		return nil
	}
	bom := [3]byte{0xEF, 0xBB, 0xBF}
	var seen [3]byte
	count := 0

	for count < len(bom) {
		err := d.fill()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// 出错前已匹配的 BOM 前缀仍是正文，先退回再把错误交给 Next 锁定。
			if count > 0 {
				d.rPos -= count
				copy(d.scratch[d.rPos:d.rPos+count], seen[:count])
			}
			return err
		}
		if d.scratch[d.rPos] != bom[count] {
			break
		}
		seen[count] = d.scratch[d.rPos]
		d.rPos++
		count++
	}

	d.bomDone = true
	if count > 0 && count < len(bom) {
		d.rPos -= count
		copy(d.scratch[d.rPos:d.rPos+count], seen[:count])
	}
	return nil
}

// readLine 跨任意分片读取单行（支持 \n、\r\n、单独 \r），并对单行字节长度执行上限检查。
// 当返回 isBlank == true 时表示读到了作为帧边界的空行。
func (d *Decoder) readLine() (line string, isBlank bool, err error) {
	d.lineBuf = d.lineBuf[:0]
	for {
		if d.rPos >= d.wPos {
			if err := d.fill(); err != nil {
				if errors.Is(err, io.EOF) {
					d.lineBuf = d.lineBuf[:0]
					return "", false, io.EOF
				}
				return "", false, err
			}
		}

		chunk := d.scratch[d.rPos:d.wPos]
		idx := bytes.IndexAny(chunk, "\r\n")
		if idx == -1 {
			if len(d.lineBuf)+len(chunk) > d.maxFrameBytes {
				return "", false, fmt.Errorf("%w: single line exceeds %d bytes", ErrFrameTooLarge, d.maxFrameBytes)
			}
			d.lineBuf = append(d.lineBuf, chunk...)
			d.rPos = d.wPos
			continue
		}

		delim := chunk[idx]
		if len(d.lineBuf)+idx > d.maxFrameBytes {
			return "", false, fmt.Errorf("%w: single line exceeds %d bytes", ErrFrameTooLarge, d.maxFrameBytes)
		}
		d.lineBuf = append(d.lineBuf, chunk[:idx]...)
		d.rPos += idx + 1

		// 若行尾遇到 '\r'，继续预看紧随其后的下一字节是否为 '\n'，确保跨 Read 边界的 \r\n 不会被拆成两行。
		if delim == '\r' {
			if fillErr := d.fill(); fillErr != nil && !errors.Is(fillErr, io.EOF) {
				return "", false, fillErr
			}
			if d.rPos < d.wPos && d.scratch[d.rPos] == '\n' {
				d.rPos++
			}
		}

		if len(d.lineBuf) == 0 {
			return "", true, nil
		}
		return string(d.lineBuf), false, nil
	}
}

// parseField 按 WHATWG SSE 规范拆解单行字段名与字段值，仅剥离紧随首个冒号后的第一个 ASCII 空格。
func parseField(line string) (field string, value string) {
	idx := strings.IndexByte(line, ':')
	if idx == -1 {
		return line, ""
	}
	rawVal := line[idx+1:]
	if len(rawVal) > 0 && rawVal[0] == ' ' {
		rawVal = rawVal[1:]
	}
	return line[:idx], rawVal
}

// Next 读取并返回下一个以空行结束且至少包含一行 data 字段的完整 SSE 帧。
// 流正常结束时返回 io.EOF；若流末尾存在未以空行结束的半截帧，按 WHATWG 规范丢弃并返回 io.EOF。
func (d *Decoder) Next() (Frame, error) {
	if d == nil || d.r == nil {
		return Frame{}, errors.New("sse: decoder is not initialized")
	}
	if d.err != nil {
		return Frame{}, d.err
	}
	if err := d.consumeBOM(); err != nil {
		d.err = err
		return Frame{}, err
	}

	var (
		eventName  string
		eventID    string
		dataBuf    strings.Builder
		hasData    bool
		frameBytes int
	)

	for {
		line, isBlank, err := d.readLine()
		if err != nil {
			d.err = err
			return Frame{}, err
		}

		if isBlank {
			if !hasData {
				eventName = ""
				eventID = ""
				frameBytes = 0
				continue
			}
			return Frame{
				Event: eventName,
				Data:  dataBuf.String(),
				ID:    eventID,
			}, nil
		}

		// ':' 开头的注释/心跳行不计入帧字节总额，避免网关长耗时空转连续发送无空行心跳误触发超限。
		if line[0] == ':' {
			continue
		}

		frameBytes += len(line)
		if frameBytes > d.maxFrameBytes {
			d.err = fmt.Errorf("%w: frame exceeds %d bytes", ErrFrameTooLarge, d.maxFrameBytes)
			return Frame{}, d.err
		}

		field, value := parseField(line)
		switch field {
		case "event":
			eventName = value
		case "data":
			if hasData {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(value)
			hasData = true
		case "id":
			if !strings.ContainsRune(value, '\x00') {
				eventID = value
			}
		default:
			// retry 及未知字段名按规范忽略。
		}
	}
}
