// Command rebuild_manifest recreates archive_manifest rows from the archive
// files that already exist under ARCHIVE_DIR. Use it when the table was lost
// or emptied but {ARCHIVE_DIR}/temp_log/{YYYY}/{MM}/temp_log_{YYYY-MM-DD}.json
// files are still on disk.
//
// It only writes archive_manifest; it never touches temp_log or the files.
// Safe to re-run: existing rows are left alone unless -force is given.
//
// ARCHIVE_DIR must be the same value the service used when it wrote the
// files, because the manifest stores file_path built from it.
//
// Usage (from the repo root, DB_* set via .env or the environment):
//
//	go run ./script/rebuild_manifest [-dry-run] [-force]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/joho/godotenv"
	"gorm.io/gorm/clause"

	"tms-backend/internal/database"
	"tms-backend/internal/models"
	"tms-backend/internal/services"
)

var fileNameRe = regexp.MustCompile(`^temp_log_(\d{4}-\d{2}-\d{2})\.json$`)

func main() {
	dryRun := flag.Bool("dry-run", false, "print what would be written without touching the database")
	force := flag.Bool("force", false, "overwrite file_path/row_count/archived_at of rows that already exist")
	flag.Parse()

	_ = godotenv.Load()
	// ARCHIVE_DIR is read in the services package init, which runs before
	// godotenv.Load above, so re-read it here when it only lives in .env.
	archiveDir := services.ArchiveDir()
	if dir := os.Getenv("ARCHIVE_DIR"); dir != "" {
		archiveDir = dir
	}

	root := filepath.Join(archiveDir, "temp_log")
	if _, err := os.Stat(root); err != nil {
		log.Fatalf("archive directory %s not readable: %v", root, err)
	}

	if !*dryRun {
		database.Connect()
	}

	loc := database.GetThailandTime().Location()

	var found, inserted, skipped, invalid int

	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		m := fileNameRe.FindStringSubmatch(d.Name())
		if m == nil {
			return nil
		}
		found++
		day := m[1]

		parsed, err := time.Parse("2006-01-02", day)
		if err != nil {
			log.Printf("SKIP %s: bad date in file name: %v", path, err)
			invalid++
			return nil
		}

		// Must live at {root}/{YYYY}/{MM}/ so file_path matches writeArchiveFile.
		wantDir := filepath.Join(root, parsed.Format("2006"), parsed.Format("01"))
		if filepath.Clean(filepath.Dir(path)) != filepath.Clean(wantDir) {
			log.Printf("SKIP %s: expected under %s", path, wantDir)
			invalid++
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			log.Printf("SKIP %s: read failed: %v", path, err)
			invalid++
			return nil
		}
		var rows []models.TempLog
		if err := json.Unmarshal(data, &rows); err != nil {
			log.Printf("SKIP %s: not a valid archive JSON array: %v", path, err)
			invalid++
			return nil
		}
		if len(rows) == 0 {
			log.Printf("SKIP %s: file has 0 rows", path)
			invalid++
			return nil
		}

		info, err := d.Info()
		if err != nil {
			log.Printf("SKIP %s: stat failed: %v", path, err)
			invalid++
			return nil
		}

		manifest := models.ArchiveManifest{
			SourceTable: "temp_log",
			PeriodDate:  day,
			FilePath:    path,
			RowCount:    len(rows),
			ArchivedAt:  info.ModTime().In(loc).Truncate(time.Second),
		}

		if *dryRun {
			fmt.Printf("WOULD UPSERT %s rows=%d file=%s\n", day, manifest.RowCount, manifest.FilePath)
			inserted++
			return nil
		}

		onConflict := clause.OnConflict{
			Columns:   []clause.Column{{Name: "source_table"}, {Name: "period_date"}},
			DoNothing: true,
		}
		if *force {
			onConflict = clause.OnConflict{
				Columns:   []clause.Column{{Name: "source_table"}, {Name: "period_date"}},
				DoUpdates: clause.AssignmentColumns([]string{"file_path", "row_count", "archived_at"}),
			}
		}
		res := database.DB.Clauses(onConflict).Create(&manifest)
		if res.Error != nil {
			log.Printf("FAIL %s: %v", day, res.Error)
			invalid++
			return nil
		}
		if res.RowsAffected == 0 {
			skipped++ // already present, left untouched
		} else {
			inserted++
		}
		return nil
	})
	if walkErr != nil {
		log.Fatalf("walk %s: %v", root, walkErr)
	}

	log.Printf("done: found=%d written=%d already-present=%d skipped/invalid=%d dry-run=%v force=%v",
		found, inserted, skipped, invalid, *dryRun, *force)
}
