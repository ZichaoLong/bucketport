package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	bolt "go.etcd.io/bbolt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func scaleInput(i int, random bool) dsInput {
	d := i / 3000
	j := i % 3000
	kind := []string{"calibration", "depth_maps", "rgb_frames"}[j/1000]
	p := fmt.Sprintf("scenes/room-%05d/clip-%06d/camera_03/%s/frame%06d.dat", d/10, d, kind, j%1000)
	if random {
		p = fmt.Sprintf("scenes/room-%05d/clip-%06d/camera_03/%s/%x.dat", d/10, d, kind, sha256.Sum256([]byte(fmt.Sprint(d, "-", j%1000))))
	}
	m := fileMark{Size: int64(10000 + i*37117%664657), ModTime: 1723234567812312345 + int64(i)*1749161, Ctime: 1765432109876123456 + int64(i)*7373911, Device: 77321, Inode: uint64(2345678 + i)}
	return synthIn(p, m)
}
func synthIn(p string, m fileMark) dsInput {
	mode := uint32(0644)
	return dsInput{File: dsFile{Path: p, Bytes: m.Size, Mtime: stamp(time.Unix(0, m.ModTime)), Mode: &mode, SourceID: digestID(fmt.Sprint(m))}, Mark: &m}
}

func TestScratchScale(t *testing.T) {
	n, e := strconv.Atoi(os.Getenv("BP_SCALE"))
	if e != nil {
		t.Skip()
	}
	check := func(e error) {
		if e != nil {
			t.Fatal(e)
		}
	}
	for _, mode := range []string{"default", "group", "random-group"} {
		t.Run(mode, func(t *testing.T) {
			db, e := bolt.Open(filepath.Join(t.TempDir(), "index"), 0600, &bolt.Options{NoSync: true})
			check(e)
			defer db.Close()
			b := dsBuild{db: db, c: &Client{}, packed: dsPacker{target: 128 << 20}}
			defer b.closeRuns()
			if strings.HasSuffix(mode, "group") {
				b.layout, e = parseLayout([]byte("{\"together\":[\"scenes/{room}/{seq}/camera_03/calibration/{frame}.dat\",\"scenes/{room}/{seq}/camera_03/depth_maps/{frame}.dat\",\"scenes/{room}/{seq}/camera_03/rgb_frames/{frame}.dat\"]}"))
				check(e)
			}

			random := strings.HasPrefix(mode, "random")
			for i := range n {
				if random {
					i = (i * 116371) % n
				}
				check(b.insert(scaleInput(i, random), false))
			}
			check(b.arrange())
			var size int64
			var index int
			order := sha256.New()
			flush := func() {
				if size > 0 {
					b.packed.objects = append(b.packed.objects, dsObject{Hash: dsHash([]byte(fmt.Sprint(index))), Bytes: size})
					size = 0
					index++
				}
			}
			last := ""
			check(b.eachOrdered(func(seq, k []byte, in dsInput, g groupState) error {
				group, _, _ := strings.Cut(string(seq), "\x00")
				if group != last && size+g.Size > 128<<20 {
					flush()
				}
				last = group
				p := in.File.Path
				n := in.File.Bytes
				if size+n > 128<<20 {
					flush()
				}
				fmt.Fprintf(order, "%s\t%d\t%d\t%d\n", p, n, index, size)
				h := sha256.Sum256([]byte("data:" + p))
				err := b.record(in, []buildSpan{{index, size, n}}, hex.EncodeToString(h[:]))
				size += n
				return err
			}))
			flush()
			check(b.results.flush())
			count := 0
			prev := ""
			check(b.batchRows(func(f dsFile) error {
				if dsKey(f.Path) <= prev {
					return fail("wrong result order")
				}
				prev = dsKey(f.Path)
				count++
				return f.validate()
			}))
			peak := max(b.inputs.peak+b.sorted.peak, b.sorted.size()+b.groups.size()+b.results.peak, b.sorted.size()+b.groups.peak)
			if count != n {
				t.Fatal(count)
			}
			t.Logf("rows=%d upper bound=%.2f MiB layout=%x", count, float64(peak)/(1<<20), order.Sum(nil))
		})
	}
}
