// Command migrate explicitly creates or upgrades the agent persistence tables.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/collie-agent/codex-go/internal/config"
	"github.com/collie-agent/codex-go/internal/database"
	"github.com/collie-agent/codex-go/internal/logging"
)

func main() {
	configPath := flag.String("config", "", "YAML file containing persistence settings")
	logDir := flag.String("log-dir", "", "log directory (default ./logs)")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: migrate [--config path]\nInitialize the configured database. MySQL uses CODEX_MYSQL_URL by default. Safe to repeat.")
		flag.PrintDefaults()
	}
	logging.ParseFlags()
	if err := logging.Setup(*logDir, ""); err != nil {
		log.Printf("[ERROR] %v", err)
		os.Exit(1)
	}
	if err := migrate(*configPath); err != nil {
		log.Printf("[ERROR] %v", err)
		os.Exit(1)
	}
	log.Print("[INFO] database migration completed")
}

func migrate(configPath string) error {
	ctx := context.Background()
	persistence, err := config.LoadPersistence(configPath)
	if err != nil {
		return err
	}
	db, err := database.OpenConfigured(ctx, persistence)
	if err != nil {
		return err
	}
	defer database.Close(db)
	return database.Migrate(ctx, db)
}
