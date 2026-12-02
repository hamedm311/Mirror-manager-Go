package health

import (
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

type configVolume = config.Volume

func errLowSpace() error { return volume.ErrLowSpace }

func testInput(root string, ups []string, failures int, success time.Time) Input {
	m := config.Mirror{ID: "m", Name: "M", Path: root, Upstreams: ups}
	m.Health.Kind = "apt"
	m.Health.MaxAge.Duration = 6 * time.Hour
	return Input{Mirror: m, Volume: config.Volume{ID: "v"}, LastSuccess: success, ConsecutiveFailures: failures}
}
