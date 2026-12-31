package k8s

import (
	"encoding/json"
	"os"
	"time"
)

func (e *ExecutionInventory) sampleInventory(path string) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	encoder := json.NewEncoder(file)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			at := time.Now().UTC()
			snapshot, ok := request(e, e.ctx, (*executionLoop).copyInventory)
			if !ok {
				return
			}
			snapshot.sortAndCollectSurvivors()
			_ = encoder.Encode(struct {
				TS        time.Time `json:"ts"`
				Inventory Inventory `json:"inventory"`
			}{at, snapshot})
		}
	}
}
