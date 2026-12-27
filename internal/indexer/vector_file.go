package indexer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

const (
	indexStorageVersionV1 = 1
	indexStorageVersionV2 = 2

	vectorFileMagic         = "CPVEC001"
	vectorFileFormatVersion = uint32(1)
	vectorFileHeaderSize    = 32

	vectorDTypeFloat32 uint8 = 1
	vectorDTypeFloat64 uint8 = 2

	maxVectorDimension = 65536
	maxVectorCount     = 1_000_000
	maxVectorFileBytes = uint64(2 * 1024 * 1024 * 1024) // 2 GiB safety cap
)

func vectorDTypeName(dtype uint8) (string, int, error) {
	switch dtype {
	case vectorDTypeFloat32:
		return "float32", 4, nil
	case vectorDTypeFloat64:
		return "float64", 8, nil
	default:
		return "", 0, fmt.Errorf("%w: unsupported vector dtype %d", ErrCorruptedIndex, dtype)
	}
}

func parseVectorDTypeName(name string) (uint8, int, error) {
	switch name {
	case "float32":
		return vectorDTypeFloat32, 4, nil
	case "float64":
		return vectorDTypeFloat64, 8, nil
	default:
		return 0, 0, fmt.Errorf("%w: unsupported vector dtype %q", ErrCorruptedIndex, name)
	}
}

const vectorGenHexLen = 32

func isVectorFileName(name string) bool {
	if strings.ContainsAny(name, `/\`+"\x00") {
		return false
	}
	const prefix = "vectors."
	const suffix = ".bin"
	if len(name) != len(prefix)+vectorGenHexLen+len(suffix) {
		return false
	}
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
		return false
	}
	gen := name[len(prefix) : len(name)-len(suffix)]
	for i := 0; i < len(gen); i++ {
		c := gen[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isVectorTempFileName(name string) bool {
	if strings.ContainsAny(name, `/\`+"\x00") {
		return false
	}
	return strings.HasPrefix(name, "vectors.") &&
		strings.HasSuffix(name, ".tmp") &&
		len(name) > len("vectors..tmp")
}

func generateVectorFileName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate vector generation id: %w", err)
	}
	return "vectors." + hex.EncodeToString(b[:]) + ".bin", nil
}

func checkedVectorFileSize(count, dim, elemSize int) (uint64, error) {
	if count < 0 || uint64(count) > maxVectorCount {
		return 0, fmt.Errorf("%w: vector count %d exceeds limit %d", ErrCorruptedIndex, count, maxVectorCount)
	}
	if dim <= 0 || uint64(dim) > maxVectorDimension {
		return 0, fmt.Errorf("%w: vector dimension %d out of range [1, %d]", ErrCorruptedIndex, dim, maxVectorDimension)
	}
	payload := uint64(count) * uint64(dim) * uint64(elemSize)
	total := uint64(vectorFileHeaderSize) + payload
	if total > maxVectorFileBytes {
		return 0, fmt.Errorf("%w: vector file size %d exceeds limit %d", ErrCorruptedIndex, total, maxVectorFileBytes)
	}
	return total, nil
}

// encodeVectorFile encodes all document embeddings into a little-endian binary
// vector matrix with a 32-byte header and returns the raw file bytes along with
// a single SHA-256 hex digest covering both header and payload.
func encodeVectorFile(docs []CodeDocument, dtype uint8) ([]byte, string, int, error) {
	if len(docs) == 0 {
		return nil, "", 0, nil
	}
	_, elemSize, err := vectorDTypeName(dtype)
	if err != nil {
		return nil, "", 0, err
	}
	dim := len(docs[0].Embedding)
	totalSize, err := checkedVectorFileSize(len(docs), dim, elemSize)
	if err != nil {
		return nil, "", 0, err
	}

	buf := make([]byte, totalSize)
	copy(buf[0:8], vectorFileMagic)
	binary.LittleEndian.PutUint32(buf[8:12], vectorFileFormatVersion)
	buf[12] = dtype
	// buf[13:16] reserved zeros
	binary.LittleEndian.PutUint32(buf[16:20], uint32(dim))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(len(docs)))
	// buf[24:32] reserved tail zeros

	offset := vectorFileHeaderSize
	for _, doc := range docs {
		if len(doc.Embedding) != dim {
			return nil, "", 0, fmt.Errorf(
				"%w: chunk %d embedding dimension %d does not match expected %d",
				ErrCorruptedIndex,
				doc.Chunk.ID,
				len(doc.Embedding),
				dim,
			)
		}
		for _, v := range doc.Embedding {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, "", 0, fmt.Errorf(
					"%w: chunk %d embedding contains non-finite value",
					ErrCorruptedIndex,
					doc.Chunk.ID,
				)
			}
			if dtype == vectorDTypeFloat32 {
				f32 := float32(v)
				if math.IsNaN(float64(f32)) || math.IsInf(float64(f32), 0) {
					return nil, "", 0, fmt.Errorf(
						"%w: chunk %d embedding value %g overflows float32",
						ErrCorruptedIndex,
						doc.Chunk.ID,
						v,
					)
				}
				binary.LittleEndian.PutUint32(buf[offset:offset+4], math.Float32bits(f32))
				offset += 4
			} else {
				binary.LittleEndian.PutUint64(buf[offset:offset+8], math.Float64bits(v))
				offset += 8
			}
		}
	}

	sum := sha256.Sum256(buf)
	return buf, hex.EncodeToString(sum[:]), dim, nil
}

// decodeVectorFile validates and decodes a generation vector file through
// rootFS into a single contiguous []float64 backing slice, returning one row
// slice per document. All bounds and exact file size are checked before any
// payload allocation.
func decodeVectorFile(
	rootFS *os.Root,
	fileName string,
	expectedSHA256 string,
	expectedDType string,
	expectedDim int,
	expectedCount int,
) ([][]float64, error) {
	if !isVectorFileName(fileName) {
		return nil, fmt.Errorf("%w: invalid vector file name %q", ErrCorruptedIndex, fileName)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if len(wantSHA) != 64 {
		return nil, fmt.Errorf("%w: invalid vector_sha256 length", ErrCorruptedIndex)
	}
	wantDType, elemSize, err := parseVectorDTypeName(expectedDType)
	if err != nil {
		return nil, err
	}
	expectedSize, err := checkedVectorFileSize(expectedCount, expectedDim, elemSize)
	if err != nil {
		return nil, err
	}

	preInfo, err := rootFS.Lstat(fileName)
	if err != nil {
		return nil, fmt.Errorf("%w: lstat vector file %q: %v", ErrCorruptedIndex, fileName, err)
	}
	if !preInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: vector file %q is not a regular file", ErrCorruptedIndex, fileName)
	}
	if preInfo.Size() != int64(expectedSize) {
		return nil, fmt.Errorf(
			"%w: vector file %q size %d does not match expected %d",
			ErrCorruptedIndex,
			fileName,
			preInfo.Size(),
			expectedSize,
		)
	}

	file, err := rootFS.Open(fileName)
	if err != nil {
		return nil, fmt.Errorf("%w: open vector file %q: %v", ErrCorruptedIndex, fileName, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: stat opened vector file %q: %v", ErrCorruptedIndex, fileName, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: opened vector file %q is not a regular file", ErrCorruptedIndex, fileName)
	}
	if !os.SameFile(preInfo, info) {
		return nil, fmt.Errorf("%w: vector file %q changed between lstat and open", ErrCorruptedIndex, fileName)
	}
	if info.Size() != int64(expectedSize) {
		return nil, fmt.Errorf(
			"%w: opened vector file %q size %d does not match expected %d",
			ErrCorruptedIndex,
			fileName,
			info.Size(),
			expectedSize,
		)
	}

	raw := make([]byte, expectedSize)
	if _, err := io.ReadFull(file, raw); err != nil {
		return nil, fmt.Errorf("%w: read vector file %q: %v", ErrCorruptedIndex, fileName, err)
	}
	var extra [1]byte
	if n, err := file.Read(extra[:]); n != 0 || err != io.EOF {
		return nil, fmt.Errorf("%w: vector file %q contains unexpected trailing data", ErrCorruptedIndex, fileName)
	}

	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != wantSHA {
		return nil, fmt.Errorf("%w: vector file %q SHA-256 mismatch", ErrCorruptedIndex, fileName)
	}

	if string(raw[0:8]) != vectorFileMagic {
		return nil, fmt.Errorf("%w: vector file %q invalid magic", ErrCorruptedIndex, fileName)
	}
	if ver := binary.LittleEndian.Uint32(raw[8:12]); ver != vectorFileFormatVersion {
		return nil, fmt.Errorf("%w: vector file %q unsupported format version %d", ErrCorruptedIndex, fileName, ver)
	}
	if raw[12] != wantDType {
		return nil, fmt.Errorf("%w: vector file %q dtype %d does not match manifest %d", ErrCorruptedIndex, fileName, raw[12], wantDType)
	}
	if raw[13] != 0 || raw[14] != 0 || raw[15] != 0 {
		return nil, fmt.Errorf("%w: vector file %q non-zero reserved header bytes", ErrCorruptedIndex, fileName)
	}
	if dim := int(binary.LittleEndian.Uint32(raw[16:20])); dim != expectedDim {
		return nil, fmt.Errorf("%w: vector file %q dimension %d does not match manifest %d", ErrCorruptedIndex, fileName, dim, expectedDim)
	}
	if count := int(binary.LittleEndian.Uint32(raw[20:24])); count != expectedCount {
		return nil, fmt.Errorf("%w: vector file %q count %d does not match manifest %d", ErrCorruptedIndex, fileName, count, expectedCount)
	}
	for i := 24; i < vectorFileHeaderSize; i++ {
		if raw[i] != 0 {
			return nil, fmt.Errorf("%w: vector file %q non-zero reserved tail bytes", ErrCorruptedIndex, fileName)
		}
	}

	backing := make([]float64, expectedCount*expectedDim)
	rows := make([][]float64, expectedCount)
	offset := vectorFileHeaderSize
	for i := 0; i < expectedCount; i++ {
		start := i * expectedDim
		row := backing[start : start+expectedDim]
		if wantDType == vectorDTypeFloat32 {
			for j := 0; j < expectedDim; j++ {
				v := float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[offset : offset+4])))
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, fmt.Errorf("%w: vector %d contains non-finite value", ErrCorruptedIndex, i)
				}
				row[j] = v
				offset += 4
			}
		} else {
			for j := 0; j < expectedDim; j++ {
				v := math.Float64frombits(binary.LittleEndian.Uint64(raw[offset : offset+8]))
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, fmt.Errorf("%w: vector %d contains non-finite value", ErrCorruptedIndex, i)
				}
				row[j] = v
				offset += 8
			}
		}
		rows[i] = row
	}
	return rows, nil
}
