package upstream

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

// ImageRef 是会话历史中的一张图片引用。
type ImageRef struct {
	Seq       int    `json:"seq"`
	ImageID   string `json:"image_id"`
	MediaType string `json:"media_type"`
}

// ImageHistoryStore 按会话保存历史图片的上传编号，参考 app/image_history.py。
type ImageHistoryStore struct {
	db *store.DB
}

func NewImageHistoryStore(db *store.DB) *ImageHistoryStore {
	return &ImageHistoryStore{db: db}
}

// Append 追加本轮图片，返回分配到的序号；同会话已有图片不重复追加。
func (s *ImageHistoryStore) Append(ctx context.Context, key string, images [][2]string) ([]int, error) {
	if s == nil || s.db == nil || key == "" || len(images) == 0 {
		return nil, nil
	}
	now := time.Now().Unix()
	var seqs []int
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		var top sql.NullInt64
		_ = tx.QueryRowContext(ctx, "SELECT MAX(seq) FROM conversation_images WHERE conversation_key = ?", key).Scan(&top)
		seq := int(top.Int64)
		existing := map[string]bool{}
		rows, err := tx.QueryContext(ctx, "SELECT image_id FROM conversation_images WHERE conversation_key = ?", key)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			existing[id] = true
		}
		rows.Close()
		for _, pair := range images {
			imageID, mediaType := pair[0], pair[1]
			if imageID == "" || existing[imageID] {
				continue
			}
			seq++
			if mediaType == "" {
				mediaType = "image/png"
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO conversation_images(conversation_key, seq, image_id, media_type, created_at) VALUES(?,?,?,?,?)",
				key, seq, imageID, mediaType, now); err != nil {
				return err
			}
			existing[imageID] = true
			seqs = append(seqs, seq)
		}
		return nil
	})
	return seqs, err
}

// List 返回会话图片列表；超过 ttl 未使用时清空并返回空。
func (s *ImageHistoryStore) List(ctx context.Context, key string, ttl int64) ([]ImageRef, error) {
	if s == nil || s.db == nil || key == "" {
		return nil, nil
	}
	rows, err := s.db.Read().QueryContext(ctx,
		"SELECT seq, image_id, media_type, created_at FROM conversation_images WHERE conversation_key = ? ORDER BY seq", key)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []ImageRef
	var newest int64
	for rows.Next() {
		var ref ImageRef
		var created int64
		if err := rows.Scan(&ref.Seq, &ref.ImageID, &ref.MediaType, &created); err != nil {
			return nil, err
		}
		if created > newest {
			newest = created
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	if ttl > 0 && newest < time.Now().Unix()-ttl {
		_ = s.Clear(ctx, key)
		return nil, nil
	}
	return out, nil
}

func (s *ImageHistoryStore) Get(ctx context.Context, key string, seq int) *ImageRef {
	items, _ := s.List(ctx, key, 0)
	for i := range items {
		if items[i].Seq == seq {
			return &items[i]
		}
	}
	return nil
}

func (s *ImageHistoryStore) Clear(ctx context.Context, key string) error {
	if s == nil || s.db == nil || key == "" {
		return nil
	}
	_, err := s.db.Write().ExecContext(ctx, "DELETE FROM conversation_images WHERE conversation_key = ?", key)
	return err
}

func (s *ImageHistoryStore) Prune(ctx context.Context, ttl int64) error {
	if s == nil || s.db == nil {
		return nil
	}
	if ttl < 0 {
		ttl = 0
	}
	_, err := s.db.Write().ExecContext(ctx, "DELETE FROM conversation_images WHERE created_at < ?", time.Now().Unix()-ttl)
	return err
}
