package pg

import (
        "encoding/json"
        "fmt"

        "shards/internal/model"
)

// marshalTrace — сенсорная трасса в JSONB.
func marshalTrace(trace []model.SensorSample) (string, error) {
        b, err := json.Marshal(trace)
        return string(b), err
}

// unmarshalTrace — JSONB обратно в трассу.
func unmarshalTrace(s string) ([]model.SensorSample, error) {
        if s == "" || s == "null" {
                return nil, nil
        }
        var out []model.SensorSample
        if err := json.Unmarshal([]byte(s), &out); err != nil {
                return nil, fmt.Errorf("sensor_trace: %w", err)
        }
        return out, nil
}

// unmarshalPolygon — полигон зоны: JSONB массив [[lat,lng],…] или объект GeoJSON.
func unmarshalPolygon(s string, out *[]model.GeoPoint) error {
        // 1) Простой формат [[lat,lng],...]
        if err := json.Unmarshal([]byte(s), &out); err == nil {
                return nil
        }
        // 2) GeoJSON Polygon [[[lng,lat],...]]
        var gj struct {
                Coordinates [][][]float64 `json:"coordinates"`
        }
        if err := json.Unmarshal([]byte(s), &gj); err != nil {
                return fmt.Errorf("polygon: %w", err)
        }
        var pts []model.GeoPoint
        for _, ring := range gj.Coordinates {
                for _, c := range ring {
                        if len(c) >= 2 {
                                pts = append(pts, model.GeoPoint{Lat: c[1], Lng: c[0]})
                        }
                }
        }
        *out = pts
        return nil
}
