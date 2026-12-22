package alerts

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const stateVersion = 1

// state is what a restart must not forget. It has at most maxDeliveries messages
// and the findings of the last two days, so one small file is enough.
type state struct {
	Version    int        `json:"version"`
	Rules      []string   `json:"rules"` // rules that were checked in full before
	MutedUntil int64      `json:"muted_until,omitempty"`
	Alerts     []Alert    `json:"alerts"`
	Deliveries []Delivery `json:"deliveries"`
}

// loadState reads the file. One that cannot be read is kept under another name.
func loadState(path string) (state, error) {
	if path == "" {
		return state{}, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return state{}, nil
	}
	if err != nil {
		return state{}, err
	}
	st, err := decodeState(raw)
	if err != nil {
		return state{}, errors.Join(err, os.Rename(path, path+".broken"))
	}
	return st, nil
}

// save replaces the file in one step.
func (s *state) save(path string) error {
	if path == "" {
		return nil
	}
	s.Version = stateVersion
	raw, err := jsoncodec.Marshal(s)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

type fields map[string]any // pointers to string, int, int64, bool

func decode(raw []byte, into fields, other func(key string, val []byte, dt jsonparser.ValueType) error) error {
	var scratch []byte
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) (err error) {
		switch p := into[string(key)].(type) {
		case *string:
			*p, err = jsoncodec.String(val, dt, &scratch)
		case *int:
			*p, err = jsoncodec.Int(val, dt)
		case *int64:
			*p, err = jsoncodec.Int64(val, dt)
		case *bool:
			*p, err = jsoncodec.Bool(val, dt)
		default:
			if other != nil {
				err = other(string(key), val, dt)
			}
		}
		return err
	})
}

func decodeList[T any](val []byte, dt jsonparser.ValueType, one func([]byte, *T) error) (out []T, err error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Array {
		return nil, fmt.Errorf("expected an array, got %s", dt)
	}
	err = jsoncodec.DecodeArray(val, func(elem []byte, _ jsonparser.ValueType) error {
		var v T
		if err := one(elem, &v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

func decodeState(raw []byte) (st state, err error) {
	err = decode(raw, fields{"version": &st.Version, "muted_until": &st.MutedUntil}, func(key string, val []byte, dt jsonparser.ValueType) (err error) {
		switch key {
		case "rules":
			st.Rules, err = jsoncodec.StringSlice(val, dt, new([]byte))
		case "alerts":
			st.Alerts, err = decodeList(val, dt, func(raw []byte, a *Alert) error {
				return decode(raw, fields{"rule": &a.Rule, "key": &a.Key, "title": &a.Title, "detail": &a.Detail, "path": &a.Path, "once": &a.Once, "since": &a.Since, "last_seen": &a.Seen}, nil)
			})
		case "deliveries":
			st.Deliveries, err = decodeList(val, dt, decodeDelivery)
		}
		return err
	})
	if err == nil && st.Version != stateVersion {
		err = fmt.Errorf("unknown version %d", st.Version)
	}
	return st, err
}

func decodeDelivery(raw []byte, d *Delivery) error {
	d.Items = []Item{}
	return decode(raw, fields{
		"id": &d.ID, "test": &d.Test, "created_at": &d.CreatedAt, "state": &d.State, "attempts": &d.Attempts,
		"next_at": &d.NextAt, "http_status": &d.HTTPStatus, "error": &d.Error, "more": &d.More,
	}, func(key string, val []byte, dt jsonparser.ValueType) error {
		if key != "items" {
			return nil
		}
		items, err := decodeList(val, dt, func(raw []byte, it *Item) error {
			return decode(raw, fields{"rule": &it.Rule, "state": &it.State, "title": &it.Title, "detail": &it.Detail, "path": &it.Path, "message": &it.Message}, nil)
		})
		if items != nil {
			d.Items = items
		}
		return err
	})
}
