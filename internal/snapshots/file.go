package snapshots

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// format is that of the file around the state, and not the one that the cluster uses, which
// is in the state (ADR 0022). It changes only when an older version could no longer tell
// what the file is or whether it is whole.
const format = 1

const (
	checksumPrefix = "sha256:"
	trailerLength  = len(checksumPrefix) + 2*sha256.Size + 1
)

var errDamaged = errors.New("it is damaged or was not copied completely, because its checksum does not fit")

// Header is the first line of a snapshot. The state follows on a line of its own, and
// then the checksum of everything before it.
type Header struct {
	Format int `json:"cadastre_snapshot"`
	// Version is that of the node that took it.
	Version string    `json:"version"`
	NodeID  string    `json:"node_id"`
	TakenAt time.Time `json:"taken_at"`
}

func write(to io.Writer, header Header, state func(to io.Writer) error) error {
	buffered := bufio.NewWriterSize(to, 1<<20)
	sum := sha256.New()
	summed := io.MultiWriter(buffered, sum)
	if err := json.NewEncoder(summed).Encode(header); err != nil {
		return err
	}
	if err := state(summed); err != nil {
		return err
	}
	fmt.Fprintf(buffered, "%s%x\n", checksumPrefix, sum.Sum(nil))
	return buffered.Flush()
}

// Read returns the state in a snapshot, after it has checked that the file is whole.
func Read(path string) (Header, []byte, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return Header{}, nil, err
	}
	var header Header
	first, rest, _ := bytes.Cut(content, []byte("\n"))
	if err := json.Unmarshal(first, &header); err != nil || header.Format < 1 {
		return Header{}, nil, errors.New("it is not a snapshot of Cadastre, or its start is damaged")
	}
	if header.Format > format {
		return Header{}, nil, fmt.Errorf("it is from a newer version of Cadastre, %s; restore it with that version", header.Version)
	}
	if len(rest) < trailerLength {
		return Header{}, nil, errDamaged
	}
	summed := content[:len(content)-trailerLength]
	sum := sha256.Sum256(summed)
	if string(content[len(summed):]) != checksumPrefix+hex.EncodeToString(sum[:])+"\n" {
		return Header{}, nil, errDamaged
	}
	return header, rest[:len(rest)-trailerLength], nil
}
