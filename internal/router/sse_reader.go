package router

import (
	"bufio"
	"io"
	"sync"
)

const sseReaderSize = 4 << 10

var sseReaderPool = sync.Pool{New: func() any {
	return bufio.NewReaderSize(nil, sseReaderSize)
}}

func acquireSSEReader(source io.Reader) *bufio.Reader {
	reader := sseReaderPool.Get().(*bufio.Reader)
	reader.Reset(source)
	return reader
}

func releaseSSEReader(reader *bufio.Reader) {
	// 清除对响应体的引用，避免连接和缓冲区随池对象一起存活。
	reader.Reset(nil)
	sseReaderPool.Put(reader)
}

// readSSELine 按行读取 SSE 并限制单行最大字节数，避免异常上游发无换行大包打爆内存。
func readSSELine(reader *bufio.Reader, limit int64) ([]byte, error) {
	frag, err := reader.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		if len(frag) == 0 {
			return nil, err
		}
		if int64(len(frag)) > limit {
			return nil, errUpstreamResponseTooLarge
		}
		out := make([]byte, len(frag))
		copy(out, frag)
		return out, err
	}
	var line []byte
	for {
		if int64(len(line)+len(frag)) > limit {
			return nil, errUpstreamResponseTooLarge
		}
		line = append(line, frag...)
		if err != bufio.ErrBufferFull {
			return line, err
		}
		frag, err = reader.ReadSlice('\n')
	}
}
