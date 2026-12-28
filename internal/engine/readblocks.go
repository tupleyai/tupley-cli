package engine

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/kopia/kopia/repo/blob"
	"golang.org/x/sync/singleflight"
)

// blockSize is the unit in which a Reader fetches parts of a blob. It is larger
// than most requests, because small files and directories that were saved
// together sit next to each other.
const blockSize = 1 << 20

// BlockCache keeps recently used parts of encrypted blobs in memory.
type BlockCache struct {
	fetches singleflight.Group

	mu    sync.Mutex
	max   int64
	size  int64
	order *list.List // of *block, most recently used first
	byKey map[blockKey]*list.Element
}

type blockKey struct {
	blob string // bucket and full key
	n    int64
}

type block struct {
	key  blockKey
	data []byte
}

// NewBlockCache returns a cache that holds at most max bytes.
func NewBlockCache(max int64) *BlockCache {
	return &BlockCache{max: max, order: list.New(), byKey: map[blockKey]*list.Element{}}
}

// Size returns the number of bytes held.
func (c *BlockCache) Size() int64 { c.mu.Lock(); defer c.mu.Unlock(); return c.size }

func (c *BlockCache) get(k blockKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.byKey[k]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*block).data, true
}

func (c *BlockCache) put(k blockKey, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.byKey[k]; ok {
		return
	}
	c.byKey[k] = c.order.PushFront(&block{k, data})
	c.size += int64(len(data))
	for c.size > c.max && c.order.Len() > 0 {
		e := c.order.Back()
		b := c.order.Remove(e).(*block)
		delete(c.byKey, b.key)
		c.size -= int64(len(b.data))
	}
}

// rangedBlobs is s3Blobs for looking at a few files. s3Blobs fetches whole blobs
// of 20 MB and more, which suits a restore. This fetches only the parts needed
// and keeps them in memory.
type rangedBlobs struct {
	*s3Blobs
	blocks *BlockCache
}

// GetBlob implements blob.Storage.
func (s *rangedBlobs) GetBlob(ctx context.Context, id blob.ID, offset, length int64, out blob.OutputBuffer) error {
	if isCatalogued(id) || length < 0 {
		return s.s3Blobs.GetBlob(ctx, id, offset, length, out)
	}
	if offset < 0 {
		return blob.ErrInvalidRange
	}
	out.Reset()
	if length == 0 {
		return nil
	}
	first, last := offset/blockSize, (offset+length-1)/blockSize
	have := make([][]byte, last-first+1)
	for i := range have {
		have[i], _ = s.blocks.get(s.key(id, first+int64(i)))
	}
	for i := 0; i < len(have); i++ {
		if have[i] != nil {
			continue
		}
		j := i + 1
		for j < len(have) && have[j] == nil {
			j++
		}
		got, err := s.fetchBlocks(ctx, id, first+int64(i), int64(j-i))
		if err != nil {
			return err
		}
		copy(have[i:j], got)
		i = j
	}
	for i, b := range have {
		start := first*blockSize + int64(i)*blockSize
		from, to := max(offset-start, 0), min(offset+length-start, blockSize)
		if to > int64(len(b)) {
			return blob.ErrInvalidRange
		}
		if _, err := out.Write(b[from:to]); err != nil {
			return err
		}
	}
	return nil
}

func (s *rangedBlobs) key(id blob.ID, n int64) blockKey {
	return blockKey{s.loc.Bucket + "/" + s.prefix + string(id), n}
}

// fetchBlocks reads count blocks with one request. The last one of a blob is
// short.
func (s *rangedBlobs) fetchBlocks(ctx context.Context, id blob.ID, first, count int64) ([][]byte, error) {
	flight := fmt.Sprintf("%s/%s%s %d+%d", s.loc.Bucket, s.prefix, id, first, count)
	v, err, _ := s.blocks.fetches.Do(flight, func() (any, error) {
		o, err := s.cli.GetObject(ctx, &s3.GetObjectInput{
			Bucket: &s.loc.Bucket, Key: aws.String(s.prefix + string(id)),
			Range: aws.String(fmt.Sprintf("bytes=%d-%d", first*blockSize, (first+count)*blockSize-1)),
		})
		if err != nil {
			return nil, s.translate("read", id, err)
		}
		defer o.Body.Close()
		left := aws.ToInt64(o.ContentLength)
		if left > count*blockSize {
			return nil, fmt.Errorf("read %s/%s: the storage ignored the requested range", s.loc, id)
		}
		blocks := make([][]byte, count)
		for i := range blocks {
			b := make([]byte, min(left, blockSize))
			if _, err := io.ReadFull(o.Body, b); err != nil {
				if errors.Is(err, io.EOF) {
					err = io.ErrUnexpectedEOF
				}
				return nil, fmt.Errorf("read %s/%s: %w", s.loc, id, err)
			}
			left -= int64(len(b))
			blocks[i] = b
			if len(b) > 0 {
				s.blocks.put(s.key(id, first+int64(i)), b)
			}
		}
		return blocks, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([][]byte), nil
}
