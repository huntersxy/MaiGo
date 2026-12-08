package expressionvector

import (
	"MaiGo/internal/common/fileio"
	"archive/zip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// expressionVectorArray 是对 numpy 二维 float32 矩阵的最小子集表示，行优先存储
type expressionVectorArray struct {
	rows int
	cols int
	data [][]float32
}

func (a expressionVectorArray) row(index int) []float32 {
	if index < 0 || index >= a.rows {
		return nil
	}
	return a.data[index]
}

// writeExpressionVectorNPZ 按 numpy savez 的格式写 npz，键名会自动补 .npy 后缀
func writeExpressionVectorNPZ(path string, arrays map[string]expressionVectorArray) error {
	_, err := writeExpressionVectorNPZInternal(path, arrays, false)
	return err
}

// writeExpressionVectorNPZWithDigest 写入 npz 并在单次序列化中同步计算 SHA-256 摘要
func writeExpressionVectorNPZWithDigest(path string, arrays map[string]expressionVectorArray) ([32]byte, error) {
	return writeExpressionVectorNPZInternal(path, arrays, true)
}

func writeExpressionVectorNPZInternal(path string, arrays map[string]expressionVectorArray, computeDigest bool) ([32]byte, error) {
	if len(arrays) == 0 {
		return [32]byte{}, fmt.Errorf("表达向量索引没有可写入的数组")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return [32]byte{}, err
	}
	temp, err := os.CreateTemp(dir, ".expression-vectors-*.npz.tmp")
	if err != nil {
		return [32]byte{}, err
	}
	tempPath := temp.Name()
	committed := false
	defer func() {
		_ = temp.Close()
		if !committed {
			_ = os.Remove(tempPath)
		}
	}()

	counter := &expressionVectorOffsetWriter{Writer: temp}
	writer := zip.NewWriter(counter)
	keys := make([]string, 0, len(arrays))
	for key := range arrays {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	buffer := make([]byte, 32*1024)
	var digest hash.Hash
	if computeDigest {
		digest = sha256.New()
	}
	for _, key := range keys {
		if strings.TrimSpace(key) == "" {
			return [32]byte{}, fmt.Errorf("表达向量索引数组键为空")
		}
		// Flush any prior body; CreateHeader closes its data descriptor.
		if err := writer.Flush(); err != nil {
			return [32]byte{}, err
		}
		name := key + ".npy"
		// Four-byte alignment is needed for a read-only float32 view. ZIP
		// readers ignore this optional alignment extra field.
		padding := (4 - (counter.offset+30+len(name)+6)%4) % 4
		extra := []byte{0x1e, 0xa1, byte(padding + 2), 0, 4, 0}
		extra = append(extra, make([]byte, padding)...)
		entry, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Extra: extra})
		if err != nil {
			return [32]byte{}, err
		}
		var target io.Writer = entry
		if digest != nil {
			_, _ = fmt.Fprintf(digest, "%d:%s", len(key), key)
			target = io.MultiWriter(entry, digest)
		}
		if err := writeExpressionVectorNPY(target, arrays[key], buffer); err != nil {
			return [32]byte{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return [32]byte{}, err
	}
	if err := temp.Sync(); err != nil {
		return [32]byte{}, err
	}
	fileio.DropCache(temp)
	if err := temp.Close(); err != nil {
		return [32]byte{}, err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return [32]byte{}, err
	}
	committed = true
	if digest != nil {
		return [32]byte(digest.Sum(nil)), nil
	}
	return [32]byte{}, nil
}

type expressionVectorOffsetWriter struct {
	io.Writer
	offset int
}

func (w *expressionVectorOffsetWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.offset += n
	return n, err
}

// readExpressionVectorNPZ 读取 npz 中的全部二维 float32 数组
func readExpressionVectorNPZ(path string) (map[string]expressionVectorArray, error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	arrays := make(map[string]expressionVectorArray, len(reader.File))
	for _, file := range reader.File {
		if !strings.HasSuffix(file.Name, ".npy") {
			continue
		}
		key := strings.TrimSuffix(file.Name, ".npy")
		if strings.TrimSpace(key) == "" {
			continue
		}
		handle, err := file.Open()
		if err != nil {
			return nil, err
		}
		array, err := decodeExpressionVectorNPY(handle, file.UncompressedSize64)
		closeErr := handle.Close()
		if err != nil {
			return nil, fmt.Errorf("表达向量索引数组 %s 解析失败: %w", key, err)
		}
		if closeErr != nil {
			return nil, closeErr
		}
		arrays[key] = array
	}
	return arrays, nil
}

var (
	npyDescrPattern   = regexp.MustCompile(`'descr'\s*:\s*'([^']+)'`)
	npyFortranPattern = regexp.MustCompile(`'fortran_order'\s*:\s*(True|False)`)
	npyShapePattern   = regexp.MustCompile(`'shape'\s*:\s*\(([^)]*)\)`)
)

const expressionVectorNPYMagic = "\x93NUMPY"

func writeExpressionVectorNPY(writer io.Writer, array expressionVectorArray, buffer []byte) error {
	header := fmt.Sprintf("{'descr': '<f4', 'fortran_order': False, 'shape': (%d, %d), }", array.rows, array.cols)
	padding := (64 - ((10 + len(header) + 1) % 64)) % 64
	header += strings.Repeat(" ", padding) + "\n"
	prefix := append([]byte(expressionVectorNPYMagic), 1, 0)
	prefix = binary.LittleEndian.AppendUint16(prefix, uint16(len(header)))
	if _, err := writer.Write(append(prefix, header...)); err != nil {
		return err
	}
	used := 0
	for _, row := range array.data {
		for _, value := range row {
			binary.LittleEndian.PutUint32(buffer[used:], math.Float32bits(value))
			used += 4
			if used == len(buffer) {
				if _, err := writer.Write(buffer); err != nil {
					return err
				}
				used = 0
			}
		}
	}
	if used == 0 {
		return nil
	}
	_, err := writer.Write(buffer[:used])
	return err
}

func decodeExpressionVectorNPY(reader io.Reader, size uint64) (expressionVectorArray, error) {
	var prefix [12]byte
	if size < 10 {
		return expressionVectorArray{}, fmt.Errorf("不是合法的 npy 文件")
	}
	if _, err := io.ReadFull(reader, prefix[:10]); err != nil {
		return expressionVectorArray{}, err
	}
	if string(prefix[:6]) != expressionVectorNPYMagic {
		return expressionVectorArray{}, fmt.Errorf("不是合法的 npy 文件")
	}
	headerStart := uint64(10)
	var headerLength uint64
	switch major := prefix[6]; major {
	case 1:
		headerLength = uint64(binary.LittleEndian.Uint16(prefix[8:10]))
	case 2, 3:
		headerStart = 12
		if size < headerStart {
			return expressionVectorArray{}, fmt.Errorf("npy 头部长度不足")
		}
		if _, err := io.ReadFull(reader, prefix[10:12]); err != nil {
			return expressionVectorArray{}, err
		}
		headerLength = uint64(binary.LittleEndian.Uint32(prefix[8:12]))
	default:
		return expressionVectorArray{}, fmt.Errorf("不支持的 npy 版本: %d", major)
	}
	if headerLength == 0 || headerLength > 1<<20 || headerLength > size-headerStart {
		return expressionVectorArray{}, fmt.Errorf("npy 头部长度异常: %d", headerLength)
	}
	headerBytes := make([]byte, int(headerLength))
	if _, err := io.ReadFull(reader, headerBytes); err != nil {
		return expressionVectorArray{}, err
	}
	header := string(headerBytes)
	descrMatch := npyDescrPattern.FindStringSubmatch(header)
	if len(descrMatch) != 2 {
		return expressionVectorArray{}, fmt.Errorf("npy 缺少 descr")
	}
	fortranMatch := npyFortranPattern.FindStringSubmatch(header)
	if len(fortranMatch) == 2 && fortranMatch[1] == "True" {
		return expressionVectorArray{}, fmt.Errorf("不支持 Fortran 顺序的 npy 数组")
	}
	shapeMatch := npyShapePattern.FindStringSubmatch(header)
	if len(shapeMatch) != 2 {
		return expressionVectorArray{}, fmt.Errorf("npy 缺少 shape")
	}
	shapeParts := strings.Split(shapeMatch[1], ",")
	dimensions := make([]int, 0, 2)
	for _, part := range shapeParts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return expressionVectorArray{}, fmt.Errorf("npy shape 非法: %q", shapeMatch[1])
		}
		dimensions = append(dimensions, value)
	}
	if len(dimensions) != 2 {
		return expressionVectorArray{}, fmt.Errorf("表达向量数组必须是二维: %v", dimensions)
	}
	rows, cols := dimensions[0], dimensions[1]
	descr := descrMatch[1]
	order := byte('<')
	if len(descr) > 0 && (descr[0] == '<' || descr[0] == '>' || descr[0] == '|') {
		order = descr[0]
		descr = descr[1:]
	}
	if order == '>' {
		return expressionVectorArray{}, fmt.Errorf("不支持大端 npy 数组")
	}
	var elementSize int
	var isFloat64 bool
	switch descr {
	case "f4":
		elementSize = 4
	case "f8":
		elementSize = 8
		isFloat64 = true
	default:
		return expressionVectorArray{}, fmt.Errorf("不支持的 npy dtype: %s", descr)
	}
	payloadSize := size - headerStart - headerLength
	if payloadSize > uint64(math.MaxInt) ||
		(rows > 0 && (cols == 0 || uint64(cols) > payloadSize/uint64(elementSize)/uint64(rows))) ||
		uint64(rows*cols)*uint64(elementSize) != payloadSize {
		return expressionVectorArray{}, fmt.Errorf("npy 数据长度不匹配: shape=%dx%d data=%d", rows, cols, payloadSize)
	}
	data := make([][]float32, 0, min(rows, 1024))
	var buffer [32 << 10]byte
	chunkElements := len(buffer) / elementSize
	for len(data) < rows {
		blockRows := min(rows-len(data), max(1, chunkElements/cols))
		blockSize := blockRows * cols
		slab := make([]float32, 0, min(blockSize, chunkElements))
		// Allocate at most one chunk ahead of the bytes actually read.
		for len(slab) < blockSize {
			count := min(blockSize-len(slab), chunkElements)
			chunk := buffer[:count*elementSize]
			if _, err := io.ReadFull(reader, chunk); err != nil {
				return expressionVectorArray{}, err
			}
			if isFloat64 {
				for i := 0; i < count; i++ {
					slab = append(slab, float32(math.Float64frombits(binary.LittleEndian.Uint64(chunk[8*i:]))))
				}
			} else {
				for i := 0; i < count; i++ {
					slab = append(slab, math.Float32frombits(binary.LittleEndian.Uint32(chunk[4*i:])))
				}
			}
		}
		for i := 0; i < blockRows; i++ {
			start, end := i*cols, (i+1)*cols
			data = append(data, slab[start:end:end])
		}
	}
	// Consume EOF to surface ZIP size/checksum errors even after a full read.
	if _, err := io.ReadFull(reader, buffer[:1]); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("npy 数据超出声明长度")
		}
		return expressionVectorArray{}, err
	}
	return expressionVectorArray{rows: rows, cols: cols, data: data}, nil
}
