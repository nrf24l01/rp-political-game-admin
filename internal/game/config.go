// Package game owns the Telegram boundary and all changes to persistent game state.
package game

import (
	"github.com/nrf24l01/rp-political-game-admin/internal/config"
)

// Config is the game process settings resolved once by internal/config.
// Aliasing the typed role configuration keeps a single source of truth and
// makes accidental field drift a compile error.
type Config = config.Game

// LoadConfig resolves config.yml plus environment overrides for the game role.
func LoadConfig() (Config, error) {
	f, err := config.Load()
	if err != nil {
		return Config{}, err
	}
	return config.ForGame(f)
}
