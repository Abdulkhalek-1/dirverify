package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
)

const (
	verifyFileName = "dir.verify"
	cacheFileName  = "dir.verify.cache"
	hashBufSize    = 32 * 1024 * 1024 // 32 MiB per-goroutine read buffer
)

// ── Manifest ─────────────────────────────────────────────────────────────────

type VerifyManifest struct {
	GeneratedAt string            `json:"generated_at"`
	SourceDir   string            `json:"source_dir"`
	Algorithm   string            `json:"algorithm"`
	TotalFiles  int               `json:"total_files"`
	Files       map[string]string `json:"files"`
}

type VerifyResult struct {
	Path   string
	Status string
}

// ── Cache ────────────────────────────────────────────────────────────────────

// CacheEntry stores the mtime+size fingerprint alongside the hash so that
// generate can skip rehashing files whose content hasn't changed.
type CacheEntry struct {
	ModTime int64  `json:"mt"` // UnixNano
	Size    int64  `json:"sz"`
	Hash    string `json:"h"`
}

type HashCache map[string]CacheEntry // slash-relative path → entry

func loadCache(absDir string) HashCache {
	data, err := os.ReadFile(filepath.Join(absDir, cacheFileName))
	if err != nil {
		return make(HashCache)
	}
	var c HashCache
	if err := json.Unmarshal(data, &c); err != nil {
		return make(HashCache)
	}
	return c
}

func saveCache(absDir string, c HashCache) {
	data, err := json.Marshal(c)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(absDir, cacheFileName), data, 0644)
}

// ── Colors ───────────────────────────────────────────────────────────────────

const (
	colorReset  = "\033[0m"
	colorRed    = "\033[31m"
	colorGreen  = "\033[32m"
	colorYellow = "\033[33m"
	colorCyan   = "\033[36m"
	colorBold   = "\033[1m"
	colorDim    = "\033[2m"
)

func colored(c, s string) string { return c + s + colorReset }

// ── Hashing ──────────────────────────────────────────────────────────────────

var bufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, hashBufSize)
		return &buf
	},
}

// hashFile returns the xxHash64 hex string and number of bytes read.
func hashFile(path string) (hash string, n int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	b := bufPool.Get().(*[]byte)
	defer bufPool.Put(b)

	h := xxhash.New()
	n, err = io.CopyBuffer(h, f, *b)
	if err != nil {
		return "", n, err
	}
	return fmt.Sprintf("%016x", h.Sum64()), n, nil
}

func numWorkers() int {
	n := runtime.NumCPU() * 4
	if n > 32 {
		n = 32
	}
	if n < 4 {
		n = 4
	}
	return n
}

// ── Progress ─────────────────────────────────────────────────────────────────

const barWidth = 30

func renderBar(done, total int) string {
	if total == 0 {
		return fmt.Sprintf("[%s]  ?%%", strings.Repeat("░", barWidth))
	}
	pct := float64(done) / float64(total)
	filled := int(pct * float64(barWidth))
	if filled > barWidth {
		filled = barWidth
	}
	return fmt.Sprintf("[%s%s] %3.0f%%",
		strings.Repeat("█", filled),
		strings.Repeat("░", barWidth-filled),
		pct*100,
	)
}

func fmtSize(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func fmtSpeed(bps float64) string {
	switch {
	case bps >= 1<<30:
		return fmt.Sprintf("%.1f GB/s", bps/(1<<30))
	case bps >= 1<<20:
		return fmt.Sprintf("%.0f MB/s", bps/(1<<20))
	default:
		return fmt.Sprintf("%.0f KB/s", bps/(1<<10))
	}
}

func fmtETA(remainingBytes int64, bps float64) string {
	if bps <= 0 || remainingBytes <= 0 {
		return ""
	}
	d := time.Duration(float64(remainingBytes) / bps * float64(time.Second))
	switch {
	case d > 10*time.Hour:
		return ""
	case d >= time.Minute:
		return fmt.Sprintf("ETA %dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d >= time.Second:
		return fmt.Sprintf("ETA %ds", int(d.Seconds()))
	default:
		return "ETA <1s"
	}
}

func clearLine() { fmt.Print("\r\033[2K") }

// printProgress overwrites the current line with a progress bar, counter,
// current filename, speed, and ETA. totalBytes is the estimated total for ETA.
func printProgress(done, total int, doneBytes, totalBytes int64, name string, elapsed float64) {
	shortName := name
	if len(shortName) > 32 {
		shortName = "…" + shortName[len(shortName)-31:]
	}
	suffix := ""
	if elapsed > 0.3 && doneBytes > 0 {
		bps := float64(doneBytes) / elapsed
		eta := fmtETA(totalBytes-doneBytes, bps)
		if eta != "" {
			suffix = fmt.Sprintf("  %s  %s", colored(colorDim, fmtSpeed(bps)), colored(colorDim, eta))
		} else {
			suffix = "  " + colored(colorDim, fmtSpeed(bps))
		}
	}
	fmt.Printf("\r\033[2K  %s  %d/%d  %s%s",
		colored(colorCyan, renderBar(done, total)),
		done, total, shortName, suffix,
	)
}

// ── Generate ─────────────────────────────────────────────────────────────────

type fileEntry struct {
	abs   string
	rel   string
	mtime int64
	size  int64
}

type genResult struct {
	rel   string
	hash  string
	mtime int64
	size  int64
	bytes int64
	err   error
}

func generate(dir string) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("cannot resolve path: %w", err)
	}
	if info, statErr := os.Stat(absDir); statErr != nil || !info.IsDir() {
		return fmt.Errorf("'%s' is not a valid directory", absDir)
	}

	cache := loadCache(absDir)
	fmt.Printf("%s Scanning %s\n", colored(colorCyan, "→"), colored(colorBold, absDir))

	// Collect file metadata with WalkDir (avoids an extra Lstat per entry vs Walk)
	var allFiles []fileEntry
	var collectSkipped int
	err = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			fmt.Printf("  %s skipping %s: %v\n", colored(colorYellow, "!"), path, walkErr)
			collectSkipped++
			return nil
		}
		if d.IsDir() {
			return nil
		}
		relNative, _ := filepath.Rel(absDir, path)
		rel := filepath.ToSlash(relNative)
		if rel == verifyFileName || rel == cacheFileName {
			return nil
		}
		fi, statErr := d.Info()
		if statErr != nil {
			fmt.Printf("  %s cannot stat %s: %v\n", colored(colorYellow, "!"), rel, statErr)
			collectSkipped++
			return nil
		}
		allFiles = append(allFiles, fileEntry{
			abs: path, rel: rel,
			mtime: fi.ModTime().UnixNano(), size: fi.Size(),
		})
		return nil
	})
	if err != nil {
		return err
	}

	total := len(allFiles)
	newCache := make(HashCache, total)
	fileHashes := make(map[string]string, total)

	// Partition into cache hits vs files that need hashing
	var toHash []fileEntry
	cacheHits := 0
	for _, f := range allFiles {
		if e, ok := cache[f.rel]; ok && e.ModTime == f.mtime && e.Size == f.size {
			fileHashes[f.rel] = e.Hash
			newCache[f.rel] = e
			cacheHits++
		} else {
			toHash = append(toHash, f)
		}
	}

	hashTotal := len(toHash)
	var hashSkipped int

	if hashTotal == 0 {
		fmt.Printf("  %s All %d files served from cache.\n",
			colored(colorGreen, "✓"), total)
	} else {
		var totalBytes int64
		for _, f := range toHash {
			totalBytes += f.size
		}
		fmt.Printf("  Files: %d  •  %s cached  •  %s to hash  •  %s\n\n",
			total,
			colored(colorGreen, fmt.Sprintf("%d", cacheHits)),
			colored(colorYellow, fmt.Sprintf("%d", hashTotal)),
			colored(colorDim, fmtSize(totalBytes)),
		)

		workers := numWorkers()
		workCh := make(chan fileEntry, workers*4)
		resCh := make(chan genResult, workers*4)

		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for w := range workCh {
					hash, n, hashErr := hashFile(w.abs)
					resCh <- genResult{
						rel: w.rel, hash: hash,
						mtime: w.mtime, size: w.size,
						bytes: n, err: hashErr,
					}
				}
			}()
		}
		go func() {
			for _, f := range toHash {
				workCh <- f
			}
			close(workCh)
			wg.Wait()
			close(resCh)
		}()

		start := time.Now()
		done := 0
		var doneBytes int64

		for r := range resCh {
			done++
			doneBytes += r.bytes
			printProgress(done, hashTotal, doneBytes, totalBytes, r.rel, time.Since(start).Seconds())

			if r.err != nil {
				hashSkipped++
				clearLine()
				fmt.Printf("  %s cannot hash %s: %v\n", colored(colorYellow, "!"), r.rel, r.err)
			} else {
				fileHashes[r.rel] = r.hash
				newCache[r.rel] = CacheEntry{ModTime: r.mtime, Size: r.size, Hash: r.hash}
			}
		}

		elapsed := time.Since(start)
		clearLine()
		fmt.Printf("  %s %d files hashed in %s  avg %s\n",
			colored(colorGreen, "✔"),
			done-hashSkipped,
			elapsed.Truncate(time.Millisecond),
			colored(colorCyan, fmtSpeed(float64(doneBytes)/elapsed.Seconds())),
		)
	}

	saveCache(absDir, newCache)

	manifest := VerifyManifest{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		SourceDir:   absDir,
		Algorithm:   "xxhash64",
		Files:       fileHashes,
		TotalFiles:  len(fileHashes),
	}
	outPath := filepath.Join(absDir, verifyFileName)
	data, marshalErr := json.MarshalIndent(manifest, "", "  ")
	if marshalErr != nil {
		return fmt.Errorf("cannot marshal manifest: %w", marshalErr)
	}
	if writeErr := os.WriteFile(outPath, data, 0644); writeErr != nil {
		return fmt.Errorf("cannot write manifest: %w", writeErr)
	}

	fmt.Printf("\n%s Manifest → %s\n", colored(colorGreen, "✔"), colored(colorBold, outPath))
	fmt.Printf("  Files     : %s\n", colored(colorCyan, fmt.Sprintf("%d", manifest.TotalFiles)))
	if cacheHits > 0 {
		fmt.Printf("  Cached    : %s\n", colored(colorGreen, fmt.Sprintf("%d", cacheHits)))
	}
	if hashSkipped+collectSkipped > 0 {
		fmt.Printf("  Skipped   : %s\n", colored(colorYellow, fmt.Sprintf("%d", hashSkipped+collectSkipped)))
	}
	return nil
}

// ── Verify ───────────────────────────────────────────────────────────────────

type verifyWork struct {
	rel          string
	expectedHash string
	fullPath     string
}

type verifyResult struct {
	rel    string
	status string
	bytes  int64
}

func verify(dir string) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("cannot resolve path: %w", err)
	}

	data, err := os.ReadFile(filepath.Join(absDir, verifyFileName))
	if err != nil {
		return fmt.Errorf("cannot read manifest: %w\n  Run 'dirverify generate <dir>' on the source first.", err)
	}
	var manifest VerifyManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}

	fmt.Printf("%s Verifying against manifest\n", colored(colorCyan, "→"))
	fmt.Printf("  Source recorded : %s\n", manifest.SourceDir)
	fmt.Printf("  Generated at    : %s\n", manifest.GeneratedAt)
	fmt.Printf("  Algorithm       : %s\n", manifest.Algorithm)
	fmt.Printf("  Files expected  : %d\n\n", manifest.TotalFiles)

	total := len(manifest.Files)
	seen := make(map[string]bool, total)
	works := make([]verifyWork, 0, total)
	for rel, hash := range manifest.Files {
		slashRel := filepath.ToSlash(rel)
		seen[slashRel] = true
		works = append(works, verifyWork{
			rel:          slashRel,
			expectedHash: hash,
			fullPath:     filepath.Join(absDir, filepath.FromSlash(slashRel)),
		})
	}
	sort.Slice(works, func(i, j int) bool { return works[i].rel < works[j].rel })

	workers := numWorkers()
	workCh := make(chan verifyWork, workers*4)
	resCh := make(chan verifyResult, workers*4)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for w := range workCh {
				hash, n, hashErr := hashFile(w.fullPath)
				var status string
				switch {
				case hashErr != nil && os.IsNotExist(hashErr):
					status = "MISSING"
				case hashErr != nil:
					status = "MISSING"
				case hash != w.expectedHash:
					status = "CORRUPTED"
				default:
					status = "OK"
				}
				resCh <- verifyResult{rel: w.rel, status: status, bytes: n}
			}
		}()
	}
	go func() {
		for _, w := range works {
			workCh <- w
		}
		close(workCh)
		wg.Wait()
		close(resCh)
	}()

	results := make([]VerifyResult, 0, total)
	start := time.Now()
	done := 0
	var doneBytes int64

	for r := range resCh {
		done++
		doneBytes += r.bytes
		elapsed := time.Since(start).Seconds()

		// Estimate remaining bytes from running average for ETA
		var estTotal int64
		if done > 0 && doneBytes > 0 {
			estTotal = doneBytes + (doneBytes/int64(done))*int64(total-done)
		}
		printProgress(done, total, doneBytes, estTotal, r.rel, elapsed)

		results = append(results, VerifyResult{Path: r.rel, Status: r.status})
		if r.status != "OK" {
			clearLine()
			switch r.status {
			case "CORRUPTED":
				fmt.Printf("  [%d/%d] %s  %s\n", done, total, colored(colorRed, "✗ CORRUPTED"), r.rel)
			case "MISSING":
				fmt.Printf("  [%d/%d] %s   %s\n", done, total, colored(colorRed, "✗ MISSING"), r.rel)
			}
		}
	}

	elapsed := time.Since(start)
	clearLine()
	speedLine := fmt.Sprintf("  %s %d files in %s", colored(colorGreen, "✔"), done, elapsed.Truncate(time.Millisecond))
	if doneBytes > 0 && elapsed.Seconds() > 0 {
		speedLine += "  " + colored(colorCyan, fmtSpeed(float64(doneBytes)/elapsed.Seconds()))
	}
	fmt.Println(speedLine)
	fmt.Println()

	// Detect EXTRA files not present in the manifest
	_ = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d == nil || d.IsDir() {
			return nil
		}
		relNative, _ := filepath.Rel(absDir, path)
		rel := filepath.ToSlash(relNative)
		if rel == verifyFileName || rel == cacheFileName {
			return nil
		}
		if !seen[rel] {
			results = append(results, VerifyResult{Path: rel, Status: "EXTRA"})
		}
		return nil
	})

	var ok, corrupted, missing, extra int
	for _, r := range results {
		switch r.Status {
		case "OK":
			ok++
		case "CORRUPTED":
			corrupted++
		case "MISSING":
			missing++
		case "EXTRA":
			extra++
			fmt.Printf("  %s  %s\n", colored(colorYellow, "? EXTRA"), r.Path)
		}
	}

	fmt.Printf("%s\n", strings.Repeat("─", 50))
	fmt.Printf("  %-12s %s\n", "OK:", colored(colorGreen, fmt.Sprintf("%d", ok)))
	if corrupted > 0 {
		fmt.Printf("  %-12s %s\n", "Corrupted:", colored(colorRed, fmt.Sprintf("%d", corrupted)))
	}
	if missing > 0 {
		fmt.Printf("  %-12s %s\n", "Missing:", colored(colorRed, fmt.Sprintf("%d", missing)))
	}
	if extra > 0 {
		fmt.Printf("  %-12s %s\n", "Extra:", colored(colorYellow, fmt.Sprintf("%d", extra)))
	}

	if corrupted+missing == 0 {
		fmt.Printf("\n%s All files verified successfully.\n", colored(colorGreen, "✔"))
	} else {
		fmt.Printf("\n%s Verification FAILED — %d problem(s) found.\n",
			colored(colorRed, "✘"), corrupted+missing)
		return fmt.Errorf("verification failed")
	}
	return nil
}

// ── Inspect ──────────────────────────────────────────────────────────────────

func inspect(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, verifyFileName))
	if err != nil {
		return fmt.Errorf("cannot read manifest: %w", err)
	}
	var manifest VerifyManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}

	fmt.Printf("%s Manifest contents\n", colored(colorCyan, "→"))
	fmt.Printf("  Source    : %s\n", manifest.SourceDir)
	fmt.Printf("  Created   : %s\n", manifest.GeneratedAt)
	fmt.Printf("  Algorithm : %s\n", manifest.Algorithm)
	fmt.Printf("  Files     : %d\n\n", manifest.TotalFiles)

	keys := make([]string, 0, len(manifest.Files))
	for k := range manifest.Files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	w := bufio.NewWriter(os.Stdout)
	for _, k := range keys {
		h := manifest.Files[k]
		if len(h) > 16 {
			h = h[:16] + "…"
		}
		fmt.Fprintf(w, "  %s  %s\n", colored(colorCyan, h), k)
	}
	w.Flush()
	return nil
}

// ── Usage ────────────────────────────────────────────────────────────────────

func usage() {
	fmt.Printf(`%s — Directory integrity verifier

%s
  dirverify generate <dir>   Hash all files and write <dir>/dir.verify
  dirverify verify   <dir>   Check files against the existing dir.verify
  dirverify inspect  <dir>   Print the contents of dir.verify

%s
  # On the source machine — after copying is done:
  dirverify generate /data/project

  # On the destination machine — to check the copy:
  dirverify verify /data/project

%s
  dir.verify        manifest file — copy this with your data.
  dir.verify.cache  local speed-up cache for generate (do NOT copy).
  Paths use forward slashes — cross-platform compatible.
  CORRUPTED = hash mismatch.  MISSING = absent file.  EXTRA = unknown file.
`,
		colored(colorBold, "dirverify"),
		colored(colorBold, "COMMANDS"),
		colored(colorBold, "WORKFLOW"),
		colored(colorBold, "NOTES"),
	)
}

// ── Entry point ──────────────────────────────────────────────────────────────

func main() {
	if len(os.Args) < 3 {
		usage()
		os.Exit(0)
	}

	cmd := strings.ToLower(os.Args[1])
	dir := os.Args[2]

	var err error
	switch cmd {
	case "generate", "gen":
		err = generate(dir)
	case "verify", "check":
		err = verify(dir)
	case "inspect", "ls":
		err = inspect(dir)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command '%s'. Use generate, verify, or inspect.\n", cmd)
		usage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "\n%s %v\n", colored(colorRed, "Error:"), err)
		os.Exit(1)
	}
}
