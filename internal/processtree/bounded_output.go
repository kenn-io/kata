package processtree

import "bytes"

// BoundedOutput retains at most Limit bytes while consuming all writes.
type BoundedOutput struct {
	buffer   bytes.Buffer
	Limit    int
	Exceeded bool
}

func (b *BoundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := max(0, b.Limit-b.buffer.Len())
	if n > remaining {
		b.Exceeded = true
		p = p[:remaining]
	}
	_, err := b.buffer.Write(p)
	return n, err
}

// Bytes returns the retained output.
func (b *BoundedOutput) Bytes() []byte { return b.buffer.Bytes() }
