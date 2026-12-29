// Package store persists conversations and messages.
package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/chat/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const convCols = `c.id::text, c.facility_id::text, c.doctor_profile_id::text, c.doctor_user_id::text, du.full_name, c.family_member_id::text, fm.full_name,
	c.patient_user_id::text, pu.full_name,
	COALESCE((SELECT pl.patient_id::text FROM patient_links pl WHERE pl.family_member_id = c.family_member_id AND pl.facility_id = c.facility_id AND pl.status = 'active'), ''),
	c.status, c.created_at, COALESCE(c.last_message_at, c.created_at),
	lm.id, lm.seq, lm.sender_role, lm.type, lm.body, lm.created_at`

// unreadExpr counts the messages of the other side the viewer has not read ($1 is the viewer).
const unreadExpr = `(SELECT count(*) FROM messages um WHERE um.conversation_id = c.id AND um.read_at IS NULL AND um.sender_role <> $1)::int`

const convFrom = ` FROM conversations c JOIN users du ON du.id = c.doctor_user_id JOIN family_members fm ON fm.id = c.family_member_id JOIN users pu ON pu.id = c.patient_user_id
	LEFT JOIN LATERAL (SELECT m.id::text AS id, m.seq, m.sender_role, m.type, m.body, m.created_at FROM messages m WHERE m.conversation_id = c.id ORDER BY m.seq DESC LIMIT 1) lm ON true`

func scanConversation(row pgx.Row) (domain.Conversation, error) {
	var c domain.Conversation
	var lmID, lmRole, lmType, lmBody *string
	var lmSeq *int64
	var lmAt *time.Time
	if err := row.Scan(&c.ID, &c.FacilityID, &c.DoctorProfileID, &c.DoctorUserID, &c.DoctorName, &c.MemberID, &c.MemberName, &c.PatientUserID, &c.ParentName, &c.PatientID,
		&c.Status, &c.CreatedAt, &c.UpdatedAt, &lmID, &lmSeq, &lmRole, &lmType, &lmBody, &lmAt, &c.Unread); err != nil {
		return domain.Conversation{}, err
	}
	if lmID != nil {
		c.LastMessage = &domain.Message{ID: *lmID, Seq: *lmSeq, ConversationID: c.ID, SenderRole: *lmRole, Type: *lmType, Text: *lmBody, SentAt: *lmAt}
	}
	return c, nil
}

// GetOrCreate returns the conversation of (doctor profile, member), creating it when there is none.
func (s *Postgres) GetOrCreate(ctx context.Context, c domain.Conversation) (domain.Conversation, bool, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO conversations (facility_id, doctor_profile_id, doctor_user_id, family_member_id, patient_user_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid) ON CONFLICT (doctor_profile_id, family_member_id) DO NOTHING RETURNING id::text`,
		c.FacilityID, c.DoctorProfileID, c.DoctorUserID, c.MemberID, c.PatientUserID).Scan(&id)
	created := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.pool.QueryRow(ctx, `SELECT id::text FROM conversations WHERE doctor_profile_id = $1 AND family_member_id = $2 AND patient_user_id = $3`,
			c.DoctorProfileID, c.MemberID, c.PatientUserID).Scan(&id)
	}
	if err != nil {
		return domain.Conversation{}, false, fmt.Errorf("get or create conversation: %w", err)
	}
	got, err := s.Get(ctx, id, domain.SenderPatient)
	return got, created, err
}

// Get returns one conversation; Unread counts what the viewer has not read.
func (s *Postgres) Get(ctx context.Context, id, viewer string) (domain.Conversation, error) {
	if !uuidRe.MatchString(id) {
		return domain.Conversation{}, domain.ErrConversationNotFound
	}
	c, err := scanConversation(s.pool.QueryRow(ctx, `SELECT `+convCols+`, `+unreadExpr+convFrom+` WHERE c.id = $2`, viewer, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Conversation{}, domain.ErrConversationNotFound
	}
	if err != nil {
		return domain.Conversation{}, fmt.Errorf("get conversation: %w", err)
	}
	return c, nil
}

func encodeCursor(t time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(t.UnixMicro(), 10) + "|" + id))
}

func decodeCursor(s string) (time.Time, string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, "", false
	}
	us, id, ok := strings.Cut(string(raw), "|")
	n, err := strconv.ParseInt(us, 10, 64)
	if !ok || err != nil || !uuidRe.MatchString(id) {
		return time.Time{}, "", false
	}
	return time.UnixMicro(n).UTC(), id, true
}

func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

// List returns conversations, newest activity first, and the cursor of the next page ("" on the last).
func (s *Postgres) List(ctx context.Context, f domain.ListFilter) ([]domain.Conversation, string, error) {
	args := []any{f.Viewer}
	var where []string
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	switch {
	case f.PatientUserID != "":
		add("c.patient_user_id = ?::uuid", f.PatientUserID)
	case f.FacilityID != "":
		add("c.facility_id = ?::uuid", f.FacilityID)
		if f.DoctorUserID != "" {
			add("c.doctor_user_id = ?::uuid", f.DoctorUserID)
		}
	default:
		return []domain.Conversation{}, "", nil
	}
	if f.Query != "" {
		args = append(args, likePattern(f.Query))
		n := "$" + strconv.Itoa(len(args))
		where = append(where, `(pu.full_name ILIKE `+n+` ESCAPE '\' OR fm.full_name ILIKE `+n+` ESCAPE '\' OR du.full_name ILIKE `+n+` ESCAPE '\' OR lm.body ILIKE `+n+` ESCAPE '\')`)
	}
	if f.UnreadOnly {
		where = append(where, unreadExpr+" > 0")
	}
	if f.Cursor != "" {
		t, id, ok := decodeCursor(f.Cursor)
		if !ok {
			return nil, "", domain.ErrInvalidCursor
		}
		args = append(args, t, id)
		where = append(where, fmt.Sprintf("(COALESCE(c.last_message_at, c.created_at), c.id) < ($%d, $%d::uuid)", len(args)-1, len(args)))
	}
	limit := f.Limit
	if limit < 1 {
		limit = domain.DefaultLimit
	}
	rows, err := s.pool.Query(ctx, `SELECT `+convCols+`, `+unreadExpr+convFrom+` WHERE `+strings.Join(where, " AND ")+
		` ORDER BY COALESCE(c.last_message_at, c.created_at) DESC, c.id DESC LIMIT `+strconv.Itoa(limit+1), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list conversations: %w", err)
	}
	defer rows.Close()
	out := []domain.Conversation{}
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan conversation: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list conversations: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = encodeCursor(last.UpdatedAt, last.ID)
	}
	return out, next, nil
}

// SetStatus opens or archives a conversation.
func (s *Postgres) SetStatus(ctx context.Context, id, status string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE conversations SET status = $2 WHERE id = $1`, id, status)
	if err != nil {
		return fmt.Errorf("set conversation status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrConversationNotFound
	}
	return nil
}

const msgCols = `m.id::text, m.seq, m.conversation_id::text, m.sender_user_id::text, m.sender_role, COALESCE(su.full_name, ''), m.type, m.body, COALESCE(m.file_id::text, ''),
	COALESCE(m.file_kind, ''), COALESCE(m.file_content_type, ''), COALESCE(m.file_size_bytes, 0), COALESCE(m.caption, ''), COALESCE(m.ref_id::text, ''),
	COALESCE(m.client_message_id::text, ''), m.created_at, m.delivered_at, m.read_at`
const msgFrom = ` FROM messages m JOIN users su ON su.id = m.sender_user_id`

func scanMessage(row pgx.Row) (domain.Message, error) {
	var m domain.Message
	var fileID, kind, ctype, caption string
	var size int64
	if err := row.Scan(&m.ID, &m.Seq, &m.ConversationID, &m.SenderUserID, &m.SenderRole, &m.SenderName, &m.Type, &m.Text, &fileID, &kind, &ctype, &size, &caption,
		&m.LabResultID, &m.ClientMessageID, &m.SentAt, &m.DeliveredAt, &m.ReadAt); err != nil {
		return domain.Message{}, err
	}
	if fileID != "" {
		m.Attachment = &domain.Attachment{FileID: fileID, Kind: kind, ContentType: ctype, SizeBytes: size, Caption: caption}
	}
	return m, nil
}

// AddMessage stores a message and moves the conversation up. A repeated client_message_id returns the stored message.
func (s *Postgres) AddMessage(ctx context.Context, m domain.Message) (domain.Message, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Message{}, false, fmt.Errorf("add message: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var fileID, kind, ctype, caption *string
	var size *int64
	if a := m.Attachment; a != nil {
		fileID, kind, ctype, size = &a.FileID, &a.Kind, &a.ContentType, &a.SizeBytes
		if a.Caption != "" {
			caption = &a.Caption
		}
	}
	var refType, refID, client *string
	if m.LabResultID != "" {
		t := "lab_result"
		refType, refID = &t, &m.LabResultID
	}
	if m.ClientMessageID != "" {
		client = &m.ClientMessageID
	}
	var id string
	err = tx.QueryRow(ctx, `INSERT INTO messages (conversation_id, sender_user_id, sender_role, type, body, file_id, file_kind, file_content_type, file_size_bytes, caption, ref_type, ref_id, client_message_id)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6::uuid, $7, $8, $9, $10, $11, $12::uuid, $13::uuid)
		ON CONFLICT (conversation_id, client_message_id) WHERE client_message_id IS NOT NULL DO NOTHING RETURNING id::text`,
		m.ConversationID, m.SenderUserID, m.SenderRole, m.Type, m.Text, fileID, kind, ctype, size, caption, refType, refID, client).Scan(&id)
	created := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `SELECT id::text FROM messages WHERE conversation_id = $1 AND client_message_id = $2 AND sender_user_id = $3`,
			m.ConversationID, m.ClientMessageID, m.SenderUserID).Scan(&id)
	}
	if err != nil {
		return domain.Message{}, false, fmt.Errorf("add message: %w", err)
	}
	if created {
		if _, err := tx.Exec(ctx, `UPDATE conversations SET last_message_at = now() WHERE id = $1`, m.ConversationID); err != nil {
			return domain.Message{}, false, fmt.Errorf("touch conversation: %w", err)
		}
	}
	out, err := scanMessage(tx.QueryRow(ctx, `SELECT `+msgCols+msgFrom+` WHERE m.id = $1`, id))
	if err != nil {
		return domain.Message{}, false, fmt.Errorf("read message: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Message{}, false, fmt.Errorf("add message: %w", err)
	}
	return out, created, nil
}

// DeleteMessage removes a message that could not be completed.
func (s *Postgres) DeleteMessage(ctx context.Context, id string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM messages WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete message: %w", err)
	}
	return nil
}

// Message returns one message of a conversation.
func (s *Postgres) Message(ctx context.Context, conversationID, id string) (domain.Message, error) {
	if !uuidRe.MatchString(id) {
		return domain.Message{}, domain.ErrMessageNotFound
	}
	m, err := scanMessage(s.pool.QueryRow(ctx, `SELECT `+msgCols+msgFrom+` WHERE m.conversation_id = $1 AND m.id = $2`, conversationID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Message{}, domain.ErrMessageNotFound
	}
	if err != nil {
		return domain.Message{}, fmt.Errorf("get message: %w", err)
	}
	return m, nil
}

// Messages returns a page ascending: the newest Limit, those before BeforeSeq, or those after AfterSeq.
func (s *Postgres) Messages(ctx context.Context, conversationID string, q domain.MessageQuery) ([]domain.Message, bool, error) {
	limit := q.Limit
	if limit < 1 {
		limit = domain.DefaultMessages
	}
	var rows pgx.Rows
	var err error
	forward := q.AfterSeq > 0
	if forward {
		rows, err = s.pool.Query(ctx, `SELECT `+msgCols+msgFrom+` WHERE m.conversation_id = $1 AND m.seq > $2 ORDER BY m.seq ASC LIMIT $3`, conversationID, q.AfterSeq, limit+1)
	} else {
		before := q.BeforeSeq
		if before == 0 {
			before = 1<<62 - 1
		}
		rows, err = s.pool.Query(ctx, `SELECT `+msgCols+msgFrom+` WHERE m.conversation_id = $1 AND m.seq < $2 ORDER BY m.seq DESC LIMIT $3`, conversationID, before, limit+1)
	}
	if err != nil {
		return nil, false, fmt.Errorf("list messages: %w", err)
	}
	defer rows.Close()
	out := []domain.Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, false, fmt.Errorf("scan message: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("list messages: %w", err)
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	if !forward {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, more, nil
}

// MarkRead sets read_at once on the other side's unread messages up to uptoSeq (0 = all).
func (s *Postgres) MarkRead(ctx context.Context, conversationID, viewer string, uptoSeq int64, at time.Time) (int, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE messages SET read_at = $4 WHERE conversation_id = $1 AND sender_role <> $2 AND read_at IS NULL AND ($3 = 0 OR seq <= $3)`,
		conversationID, viewer, uptoSeq, at)
	if err != nil {
		return 0, fmt.Errorf("mark read: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// Unread counts the other side's messages the viewer has not read.
func (s *Postgres) Unread(ctx context.Context, conversationID, viewer string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*)::int FROM messages WHERE conversation_id = $1 AND sender_role <> $2 AND read_at IS NULL`, conversationID, viewer).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count unread: %w", err)
	}
	return n, nil
}

// MessageConversation returns the conversation id of a message.
func (s *Postgres) MessageConversation(ctx context.Context, messageID string) (string, error) {
	if !uuidRe.MatchString(messageID) {
		return "", domain.ErrMessageNotFound
	}
	var id string
	err := s.pool.QueryRow(ctx, `SELECT conversation_id::text FROM messages WHERE id = $1`, messageID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrMessageNotFound
	}
	if err != nil {
		return "", fmt.Errorf("message conversation: %w", err)
	}
	return id, nil
}

// Counterparts lists the users on the other side of the filter's conversations: a patient's doctors, a doctor's (or a facility's) parents.
func (s *Postgres) Counterparts(ctx context.Context, f domain.ListFilter) ([]string, error) {
	var rows pgx.Rows
	var err error
	switch {
	case f.PatientUserID != "":
		rows, err = s.pool.Query(ctx, `SELECT DISTINCT doctor_user_id::text FROM conversations WHERE patient_user_id = $1::uuid`, f.PatientUserID)
	case f.FacilityID != "" && f.DoctorUserID != "":
		rows, err = s.pool.Query(ctx, `SELECT DISTINCT patient_user_id::text FROM conversations WHERE facility_id = $1::uuid AND doctor_user_id = $2::uuid`, f.FacilityID, f.DoctorUserID)
	case f.FacilityID != "":
		rows, err = s.pool.Query(ctx, `SELECT DISTINCT patient_user_id::text FROM conversations WHERE facility_id = $1::uuid`, f.FacilityID)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("counterparts: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan counterpart: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
