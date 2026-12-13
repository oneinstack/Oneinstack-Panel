package legacyoneinstack

import (
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"oneinstack/internal/models"
)

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Software{}); err != nil {
		t.Fatal(err)
	}
	return db
}

// An installed row with an empty origin still describes the external
// OneinStack layout. Website create/restore must see it as legacy instead of
// falling through to the managed path.
func TestInstalledMatchesEmptyOrigin(t *testing.T) {
	db := testDB(t)
	row := models.Software{Key: "nginx", Component: "nginx", Installed: true, Version: "1.28.0", InstallTime: time.Now()}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	found, err := Installed(db, "nginx")
	if err != nil {
		t.Fatalf("Installed: %v", err)
	}
	if found == nil || found.Id != row.Id {
		t.Fatalf("Installed did not match an empty-origin row: %#v", found)
	}
}

func TestInstalledMatchesLegacyOrigin(t *testing.T) {
	db := testDB(t)
	row := models.Software{Key: "tengine", Component: "tengine", Installed: true, Origin: Origin, Version: "3.1.0", InstallTime: time.Now().Add(time.Minute)}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	found, err := Installed(db, "tengine")
	if err != nil || found == nil || found.Id != row.Id {
		t.Fatalf("Installed did not match a legacy row: %#v %v", found, err)
	}
}

// A row that is installed but owned by another origin must keep winning over
// an empty-origin candidate for the same key.
func TestInstalledPrefersNewestByInstallTime(t *testing.T) {
	db := testDB(t)
	old := models.Software{Key: "nginx", Component: "nginx", Installed: true, Origin: Origin, Version: "1.24.0", InstallTime: time.Now()}
	fresh := models.Software{Key: "nginx", Component: "nginx", Installed: true, Version: "1.28.0", InstallTime: time.Now().Add(time.Minute)}
	if err := db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&fresh).Error; err != nil {
		t.Fatal(err)
	}
	found, err := Installed(db, "nginx")
	if err != nil || found == nil {
		t.Fatalf("Installed: %#v %v", found, err)
	}
	if found.Version != "1.28.0" {
		t.Fatalf("Installed returned version %q, want the newest install", found.Version)
	}
}

func TestInstalledIgnoresUninstalledRows(t *testing.T) {
	db := testDB(t)
	row := models.Software{Key: "nginx", Component: "nginx", Installed: false, Version: "1.28.0", InstallTime: time.Now()}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	found, err := Installed(db, "nginx")
	if err != nil || found != nil {
		t.Fatalf("Installed matched an uninstalled row: %#v %v", found, err)
	}
}
