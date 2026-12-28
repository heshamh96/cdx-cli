package drive

import (
	"crypto/md5"
	"crypto/subtle"
	"encoding"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
)

const quickCells = 160

// sums hashes a file the way both clouds do: MD5 for Google Drive, QuickXorHash
// for OneDrive. They share no hash, so a file that moves from one to the other
// can only be checked by computing the other's on the way. The state can be
// saved, so that a file continued after a restart is still checked as a whole.
type sums struct {
	md5   hash.Hash
	quick [quickCells]byte // every byte is XORed in at one of 160 bit positions
	n     int64
}

func newSums() *sums { return &sums{md5: md5.New()} }

func (s *sums) Write(b []byte) (int, error) {
	n := len(b)
	s.md5.Write(b)
	for at := int(s.n % quickCells); len(b) > 0; at = 0 {
		k := subtle.XORBytes(s.quick[at:], s.quick[at:], b)
		b = b[k:]
	}
	s.n += int64(n)
	return n, nil
}

func (s *sums) MD5() string { return hex.EncodeToString(s.md5.Sum(nil)) }

func (s *sums) quickXor() []byte {
	var h [21]byte
	for i, c := range s.quick {
		bit := i * 11 % quickCells
		v := uint16(c) << (bit % 8)
		h[bit/8] ^= byte(v)
		h[bit/8+1] ^= byte(v >> 8)
	}
	h[0] ^= h[20]
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], uint64(s.n))
	subtle.XORBytes(h[12:20], h[12:20], size[:])
	return h[:20]
}

// QuickXor is written as Microsoft does; rclone uses hexadecimal.
func (s *sums) QuickXor() string    { return base64.StdEncoding.EncodeToString(s.quickXor()) }
func (s *sums) QuickXorHex() string { return hex.EncodeToString(s.quickXor()) }

func (s *sums) MarshalBinary() ([]byte, error) {
	m, err := s.md5.(encoding.BinaryMarshaler).MarshalBinary()
	b := binary.BigEndian.AppendUint64(nil, uint64(s.n))
	return append(append(b, s.quick[:]...), m...), err
}

func (s *sums) UnmarshalBinary(b []byte) error {
	if len(b) < 8+quickCells {
		return errors.New("damaged checksum state")
	}
	s.n = int64(binary.BigEndian.Uint64(b))
	copy(s.quick[:], b[8:])
	s.md5 = md5.New()
	return s.md5.(encoding.BinaryUnmarshaler).UnmarshalBinary(b[8+quickCells:])
}
