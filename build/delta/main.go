// Command delta 为发行版本生成高压缩 zstd 整包与跨版本 AISBSD01 二进制差分补丁及 update-manifest.json
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const binaryDeltaMagic = "AISBSD01"

type updateManifest struct {
	Tag     string                        `json:"tag"`
	Targets map[string]updateTargetAssets `json:"targets"`
}

type updateTargetAssets struct {
	Full   *updateFullAsset   `json:"full,omitempty"`
	Deltas []updateDeltaAsset `json:"deltas,omitempty"`
}

type updateFullAsset struct {
	Asset  string `json:"asset"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type updateDeltaAsset struct {
	From       string `json:"from"`
	FromSHA256 string `json:"from_sha256"`
	Asset      string `json:"asset"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
}

func main() {
	mode := flag.String("mode", "diff", "diff | zst")
	oldPath := flag.String("old", "", "path to base binary")
	newPath := flag.String("new", "", "path to target binary")
	outPath := flag.String("out", "", "path to output file")
	tag := flag.String("tag", "", "current release tag")
	target := flag.String("target", "", "target key, e.g. windows-amd64")
	fromTag := flag.String("from", "", "source release tag for delta")
	manifestPath := flag.String("manifest", "", "path to update-manifest.json")
	flag.Parse()

	switch *mode {
	case "zst":
		raw, err := os.ReadFile(*newPath)
		must(err)
		compressed, err := compressZstd(raw)
		must(err)
		must(os.WriteFile(*outPath, compressed, 0o644))
		if *manifestPath != "" && *target != "" {
			updateManifestFile(*manifestPath, *tag, func(m *updateManifest) {
				entry := m.Targets[*target]
				entry.Full = &updateFullAsset{
					Asset:  filepath.Base(*outPath),
					SHA256: sha256Hex(raw),
					Size:   int64(len(compressed)),
				}
				m.Targets[*target] = entry
			})
		}
		fmt.Printf("zst %s: %d -> %d B (%.1f%%)\n", filepath.Base(*outPath), len(raw), len(compressed), float64(len(compressed))*100/float64(len(raw)))

	case "diff":
		oldData, err := os.ReadFile(*oldPath)
		must(err)
		newData, err := os.ReadFile(*newPath)
		must(err)
		patch, err := createBinaryDelta(oldData, newData)
		must(err)
		must(os.WriteFile(*outPath, patch, 0o644))
		if *manifestPath != "" && *target != "" && *fromTag != "" {
			updateManifestFile(*manifestPath, *tag, func(m *updateManifest) {
				entry := m.Targets[*target]
				entry.Deltas = append(entry.Deltas, updateDeltaAsset{
					From:       *fromTag,
					FromSHA256: sha256Hex(oldData),
					Asset:      filepath.Base(*outPath),
					SHA256:     sha256Hex(patch),
					Size:       int64(len(patch)),
				})
				m.Targets[*target] = entry
			})
		}
		fmt.Printf("diff %s: old=%d new=%d patch=%d B (%.2f%%)\n", filepath.Base(*outPath), len(oldData), len(newData), len(patch), float64(len(patch))*100/float64(len(newData)))

	default:
		fmt.Fprintf(os.Stderr, "unsupported mode %q\n", *mode)
		os.Exit(2)
	}
}

func updateManifestFile(path, tag string, mutate func(*updateManifest)) {
	m := updateManifest{Tag: tag, Targets: make(map[string]updateTargetAssets)}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &m)
		if m.Targets == nil {
			m.Targets = make(map[string]updateTargetAssets)
		}
	}
	if tag != "" {
		m.Tag = tag
	}
	mutate(&m)
	encoded, err := json.MarshalIndent(m, "", "  ")
	must(err)
	must(os.WriteFile(path, append(encoded, '\n'), 0o644))
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// createBinaryDelta 按经典 bsdiff（qsufsort + ctrl/diff/extra 三流）生成 AISBSD01 补丁并以 zstd 最高档压缩
func createBinaryDelta(oldData, newData []byte) ([]byte, error) {
	oldSize := len(oldData)
	newSize := len(newData)
	I := make([]int64, oldSize+1)
	V := make([]int64, oldSize+1)
	qsufsort(I, V, oldData)
	V = nil

	var ctrlBuf, diffBuf, extraBuf bytes.Buffer
	var ctrlRec [24]byte

	var scan, matchLen, pos, lastScan, lastPos, lastOffset int
	for scan < newSize {
		oldScore := 0
		scan += matchLen
		for scsc := scan; scan < newSize; scan++ {
			matchLen, pos = searchSA(I, oldData, newData[scan:])
			for ; scsc < scan+matchLen; scsc++ {
				if scsc+lastOffset >= 0 && scsc+lastOffset < oldSize && oldData[scsc+lastOffset] == newData[scsc] {
					oldScore++
				}
			}
			if (matchLen == oldScore && matchLen != 0) || matchLen > oldScore+8 {
				break
			}
			if scan+lastOffset >= 0 && scan+lastOffset < oldSize && oldData[scan+lastOffset] == newData[scan] {
				oldScore--
			}
		}
		if matchLen != oldScore || scan == newSize {
			s, sf, lenf := 0, 0, 0
			for i := 0; lastScan+i < scan && lastPos+i < oldSize; {
				if oldData[lastPos+i] == newData[lastScan+i] {
					s++
				}
				i++
				if s*2-i > sf*2-lenf {
					sf = s
					lenf = i
				}
			}
			lenb := 0
			if scan < newSize {
				sb, sbest := 0, 0
				for i := 1; scan >= lastScan+i && pos >= i; i++ {
					if oldData[pos-i] == newData[scan-i] {
						sb++
					}
					if sb*2-i > sbest*2-lenb {
						sbest = sb
						lenb = i
					}
				}
			}
			if lastScan+lenf > scan-lenb {
				overlap := (lastScan + lenf) - (scan - lenb)
				s2, ss, lens := 0, 0, 0
				for i := 0; i < overlap; i++ {
					if newData[lastScan+lenf-overlap+i] == oldData[lastPos+lenf-overlap+i] {
						s2++
					}
					if newData[scan-lenb+i] == oldData[pos-lenb+i] {
						s2--
					}
					if s2 > ss {
						ss = s2
						lens = i + 1
					}
				}
				lenf += lens - overlap
				lenb -= lens
			}
			for i := 0; i < lenf; i++ {
				diffBuf.WriteByte(newData[lastScan+i] - oldData[lastPos+i])
			}
			extraLen := (scan - lenb) - (lastScan + lenf)
			if extraLen > 0 {
				extraBuf.Write(newData[lastScan+lenf : scan-lenb])
			}
			seek := (pos - lenb) - (lastPos + lenf)
			binary.LittleEndian.PutUint64(ctrlRec[0:8], uint64(int64(lenf)))
			binary.LittleEndian.PutUint64(ctrlRec[8:16], uint64(int64(extraLen)))
			binary.LittleEndian.PutUint64(ctrlRec[16:24], uint64(int64(seek)))
			ctrlBuf.Write(ctrlRec[:])

			lastScan = scan - lenb
			lastPos = pos - lenb
			lastOffset = pos - scan
		}
	}

	ctrlZ, err := compressZstd(ctrlBuf.Bytes())
	if err != nil {
		return nil, err
	}
	diffZ, err := compressZstd(diffBuf.Bytes())
	if err != nil {
		return nil, err
	}
	extraZ, err := compressZstd(extraBuf.Bytes())
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	out.Grow(40 + len(ctrlZ) + len(diffZ) + len(extraZ))
	out.WriteString(binaryDeltaMagic)
	var hdr [32]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(newSize))
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(len(ctrlZ)))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(len(diffZ)))
	binary.LittleEndian.PutUint64(hdr[24:32], uint64(len(extraZ)))
	out.Write(hdr[:])
	out.Write(ctrlZ)
	out.Write(diffZ)
	out.Write(extraZ)
	return out.Bytes(), nil
}

func splitSA(I, V []int64, start, length, h int64) {
	if length < 16 {
		for k := start; k < start+length; {
			j := int64(1)
			x := V[I[k]+h]
			for i := int64(1); k+i < start+length; i++ {
				if V[I[k+i]+h] < x {
					x = V[I[k+i]+h]
					j = 0
				}
				if V[I[k+i]+h] == x {
					I[k+j], I[k+i] = I[k+i], I[k+j]
					j++
				}
			}
			for i := int64(0); i < j; i++ {
				V[I[k+i]] = k + j - 1
			}
			if j == 1 {
				I[k] = -1
			}
			k += j
		}
		return
	}
	x := V[I[start+length/2]+h]
	var jj, kk int64
	for i := start; i < start+length; i++ {
		if V[I[i]+h] < x {
			jj++
		}
		if V[I[i]+h] == x {
			kk++
		}
	}
	jj += start
	kk += jj
	i := start
	var j, k int64
	for i < jj {
		if V[I[i]+h] < x {
			i++
		} else if V[I[i]+h] == x {
			I[i], I[jj+j] = I[jj+j], I[i]
			j++
		} else {
			I[i], I[kk+k] = I[kk+k], I[i]
			k++
		}
	}
	for jj+j < kk {
		if V[I[jj+j]+h] == x {
			j++
		} else {
			I[jj+j], I[kk+k] = I[kk+k], I[jj+j]
			k++
		}
	}
	if jj > start {
		splitSA(I, V, start, jj-start, h)
	}
	for i := int64(0); i < kk-jj; i++ {
		V[I[jj+i]] = kk - 1
	}
	if jj == kk-1 {
		I[jj] = -1
	}
	if start+length > kk {
		splitSA(I, V, kk, start+length-kk, h)
	}
}

func qsufsort(I, V []int64, oldData []byte) {
	oldSize := int64(len(oldData))
	var buckets [256]int64
	for _, b := range oldData {
		buckets[b]++
	}
	for i := 1; i < 256; i++ {
		buckets[i] += buckets[i-1]
	}
	for i := 255; i > 0; i-- {
		buckets[i] = buckets[i-1]
	}
	buckets[0] = 0
	for i := int64(0); i < oldSize; i++ {
		buckets[oldData[i]]++
		I[buckets[oldData[i]]] = i
	}
	I[0] = oldSize
	for i := int64(0); i < oldSize; i++ {
		V[i] = buckets[oldData[i]]
	}
	V[oldSize] = 0
	for i := 1; i < 256; i++ {
		if buckets[i] == buckets[i-1]+1 {
			I[buckets[i]] = -1
		}
	}
	I[0] = -1
	for h := int64(1); I[0] != -(oldSize + 1); h += h {
		var length int64
		for i := int64(0); i < oldSize+1; {
			if I[i] < 0 {
				length -= I[i]
				i -= I[i]
			} else {
				if length != 0 {
					I[i-length] = -length
				}
				length = V[I[i]] + 1 - i
				splitSA(I, V, i, length, h)
				i += length
				length = 0
			}
		}
		if length != 0 {
			I[oldSize+1-length] = -length
		}
	}
	for i := int64(0); i < oldSize+1; i++ {
		I[V[i]] = i
	}
}

func matchLen(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func searchSA(I []int64, oldData, target []byte) (int, int) {
	st, en := 0, len(oldData)
	for en-st >= 2 {
		mid := st + (en-st)/2
		p := int(I[mid])
		rem := oldData[p:]
		n := min(len(rem), len(target))
		if bytes.Compare(rem[:n], target[:n]) < 0 {
			st = mid
		} else {
			en = mid
		}
	}
	x := matchLen(oldData[I[st]:], target)
	y := matchLen(oldData[I[en]:], target)
	if x > y {
		return x, int(I[st])
	}
	return y, int(I[en])
}

// compressZstd 调用系统 zstd -19 压缩发行整包与差分三流
func compressZstd(data []byte) ([]byte, error) {
	cmd := exec.Command("zstd", "-19", "-T0", "-q", "-c")
	cmd.Stdin = bytes.NewReader(data)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("zstd -19: %w (%s)", err, bytes.TrimSpace(errBuf.Bytes()))
	}
	return out.Bytes(), nil
}
