-- name: ListMigrations :many
SELECT name FROM migrations;

-- name: RecordMigration :exec
INSERT INTO migrations (name) VALUES (?);

-- name: CreateLinkCode :exec
INSERT INTO link_codes (code, username, expires_at) VALUES (?, ?, ?);

-- name: PeekLinkCode :one
SELECT username FROM link_codes WHERE code = ? AND expires_at > CURRENT_TIMESTAMP;

-- name: TakeLinkCode :one
DELETE FROM link_codes WHERE code = ? AND expires_at > CURRENT_TIMESTAMP RETURNING username;

-- name: SetLink :exec
INSERT INTO links (login, username) VALUES (?, ?)
ON CONFLICT (login) DO UPDATE SET username = excluded.username;

-- name: GetLink :one
SELECT username FROM links WHERE login = ?;

-- name: ListLinksOf :many
SELECT login FROM links WHERE username = ?;

-- name: GetArtifact :one
SELECT * FROM artifacts WHERE owner = ? AND slug = ?;

-- name: GetArtifactByID :one
SELECT * FROM artifacts WHERE id = ?;

-- name: CreateArtifact :one
INSERT INTO artifacts (owner, slug, title, description, conversation_id)
VALUES (?, ?, ?, ?, ?) RETURNING *;

-- name: UpdateArtifact :exec
UPDATE artifacts SET title = ?, description = ?, access = ?, conversation_id = ?, status = ?, base = ?,
    updated_at = CURRENT_TIMESTAMP
WHERE id = ?;

-- name: DeleteArtifact :exec
DELETE FROM artifacts WHERE id = ?;

-- name: ListArtifacts :many
-- Everything the given principals own, were granted, or may see as host users.
SELECT a.* FROM artifacts a
WHERE a.access = 'everyone'
   OR a.id IN (
        -- One subquery over owners and grantees: sqlc expands a slice only once.
        SELECT x.artifact_id FROM (
            SELECT o.id AS artifact_id, o.owner AS principal FROM artifacts o
            UNION ALL
            SELECT g.artifact_id, g.principal FROM grants g
        ) AS x WHERE x.principal IN (sqlc.slice('principals')))
ORDER BY a.updated_at DESC;

-- name: SetGrant :exec
INSERT INTO grants (artifact_id, principal, role) VALUES (?, ?, ?)
ON CONFLICT (artifact_id, principal) DO UPDATE SET role = excluded.role;

-- name: DeleteGrant :exec
DELETE FROM grants WHERE artifact_id = ? AND principal = ?;

-- name: ListGrants :many
SELECT * FROM grants WHERE artifact_id = ? ORDER BY principal;

-- name: CreateComment :one
INSERT INTO comments (artifact_id, parent_id, author, agent, version, block, block_text, quote, body, asked, research)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING *;

-- name: GetComment :one
SELECT * FROM comments WHERE id = ? AND artifact_id = ?;

-- name: ListComments :many
SELECT * FROM comments WHERE artifact_id = ? ORDER BY id;

-- name: SetCommentResolved :exec
UPDATE comments SET resolved = ? WHERE id = ?;

-- name: DeleteComment :exec
DELETE FROM comments WHERE id = ?;

-- name: ListReactions :many
SELECT r.* FROM reactions r JOIN comments c ON c.id = r.comment_id
WHERE c.artifact_id = ? ORDER BY r.rowid;

-- name: AddReaction :execrows
INSERT INTO reactions (comment_id, author, emoji) VALUES (?, ?, ?) ON CONFLICT DO NOTHING;

-- name: DeleteReaction :exec
DELETE FROM reactions WHERE comment_id = ? AND author = ? AND emoji = ?;

-- name: ListMentions :many
-- Comments that ask the owner's Shelley for something and were not taken yet.
SELECT c.*, a.owner, a.slug, a.title, a.conversation_id AS page_conversation_id, t.conversation_id AS thread_conversation_id
FROM comments c JOIN artifacts a ON a.id = c.artifact_id JOIN comments t ON t.id = COALESCE(c.parent_id, c.id)
WHERE a.owner = ? AND (a.conversation_id != '' OR t.conversation_id != '') AND c.asked AND NOT c.delivered
ORDER BY c.id;

-- name: ListWaitingConversations :many
-- Conversations that were handed a comment and have not said how it went.
-- A comment's conversation is its thread's, if bound, or else its page's.
SELECT DISTINCT CAST(IIF(t.conversation_id != '', t.conversation_id, a.conversation_id) AS TEXT) AS conversation_id
FROM comments c JOIN artifacts a ON a.id = c.artifact_id JOIN comments t ON t.id = COALESCE(c.parent_id, c.id)
WHERE a.owner = ? AND c.asked AND c.delivered AND NOT c.answered AND c.failed = ''
ORDER BY 1;

-- name: MarkDelivered :exec
UPDATE comments SET delivered = TRUE
WHERE comments.id = ? AND artifact_id IN (SELECT a.id FROM artifacts a WHERE a.owner = ?);

-- name: SetSeen :exec
INSERT INTO seen (artifact_id, principal, conversation, version) VALUES (?, ?, ?, ?)
ON CONFLICT (artifact_id, principal, conversation) DO UPDATE SET version = MAX(seen.version, excluded.version);

-- name: GetSeen :one
SELECT version FROM seen WHERE artifact_id = ? AND principal = ? AND conversation = ?;

-- name: SetCommentAsked :exec
UPDATE comments SET asked = TRUE WHERE id = ?;

-- name: GetCommentByID :one
SELECT * FROM comments WHERE id = ?;

-- name: ListLooks :many
SELECT * FROM looks ORDER BY owner, name;

-- name: GetLook :one
SELECT * FROM looks WHERE owner = ? AND name = ?;

-- name: SaveLook :exec
INSERT INTO looks (owner, name, body) VALUES (?, ?, ?)
ON CONFLICT (owner, name) DO UPDATE SET body = excluded.body, updated_at = CURRENT_TIMESTAMP;

-- name: DeleteLook :execrows
DELETE FROM looks WHERE owner = ? AND name = ?;

-- name: ListRecords :many
SELECT * FROM records WHERE artifact_id = ? AND (collection = sqlc.arg(collection) OR sqlc.arg(collection) = '') ORDER BY id;

-- name: CountRecords :one
SELECT COUNT(*) FROM records WHERE artifact_id = ?;

-- name: GetRecord :one
SELECT * FROM records WHERE id = ? AND artifact_id = ?;

-- name: CreateRecord :one
INSERT INTO records (artifact_id, collection, author, data) VALUES (?, ?, ?, ?) RETURNING *;

-- name: UpdateRecord :one
UPDATE records SET data = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? RETURNING *;

-- name: DeleteRecord :exec
DELETE FROM records WHERE id = ?;

-- name: CreateNotice :exec
INSERT INTO notices (recipient, actor, agent, kind, artifact_id, comment_id, body) VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: ListNotices :many
-- What is new for a person, newest first.
SELECT sqlc.embed(n), a.owner, a.slug, a.title
FROM notices n JOIN artifacts a ON a.id = n.artifact_id
WHERE n.recipient IN (sqlc.slice(principals)) AND NOT n.seen
ORDER BY n.id DESC LIMIT 100;

-- name: ListUnpushedNotices :many
SELECT sqlc.embed(n), a.owner, a.slug, a.title
FROM notices n JOIN artifacts a ON a.id = n.artifact_id
WHERE n.recipient = ? AND NOT n.seen AND NOT n.pushed
ORDER BY n.id;

-- name: MarkNoticePushed :exec
UPDATE notices SET pushed = TRUE WHERE id = ? AND recipient = ?;

-- name: MarkNoticesSeen :exec
UPDATE notices SET seen = TRUE
-- The page comes first: sqlc numbers it ?1, which the slice's expansion cannot shift.
WHERE (artifact_id = sqlc.arg(artifact_id) OR sqlc.arg(artifact_id) = 0) AND recipient IN (sqlc.slice(principals));

-- name: ThreadAuthors :many
SELECT DISTINCT author FROM comments WHERE id = sqlc.arg(thread) OR parent_id = sqlc.arg(thread);

-- name: CountUnseenNotices :one
SELECT COUNT(*) FROM notices WHERE recipient = ? AND actor = ? AND kind = ? AND artifact_id = ? AND NOT seen;

-- name: MarkThreadAnswered :exec
UPDATE comments SET answered = TRUE, failed = '' WHERE asked AND (comments.id = sqlc.arg(thread) OR parent_id = sqlc.arg(thread));

-- name: MarkConversationAnswered :exec
-- The conversation's turn ended: whatever it had been given, it is done with.
-- What an earlier turn failed on was not part of this one.
UPDATE comments SET answered = TRUE
WHERE asked AND delivered AND NOT answered AND failed = ''
  AND id IN (SELECT c.id FROM comments c JOIN artifacts a ON a.id = c.artifact_id JOIN comments t ON t.id = COALESCE(c.parent_id, c.id)
    WHERE a.owner = sqlc.arg(owner) AND IIF(t.conversation_id != '', t.conversation_id, a.conversation_id) = sqlc.arg(conversation_id));

-- name: MarkConversationFailed :many
-- The conversation's turn broke off: what it had been given is not dealt with.
UPDATE comments SET failed = sqlc.arg(failed)
WHERE asked AND delivered AND NOT answered AND failed = ''
  AND (comments.id = sqlc.arg(id) OR sqlc.arg(id) = 0)
  AND comments.id IN (SELECT c.id FROM comments c JOIN artifacts a ON a.id = c.artifact_id JOIN comments t ON t.id = COALESCE(c.parent_id, c.id)
    WHERE a.owner = sqlc.arg(owner)
    AND (IIF(t.conversation_id != '', t.conversation_id, a.conversation_id) = sqlc.arg(conversation_id) OR sqlc.arg(conversation_id) = ''))
RETURNING *;

-- name: RetryComment :exec
UPDATE comments SET delivered = FALSE, failed = '' WHERE id = ?;

-- name: SetCommentHanded :exec
UPDATE comments SET handed = TRUE WHERE id = ?;

-- name: ListConversationArtifacts :many
-- The pages the conversation works on, or on a thread of.
SELECT a.id FROM artifacts a WHERE a.owner = sqlc.arg(owner) AND (a.conversation_id = sqlc.arg(conversation_id)
  OR a.id IN (SELECT t.artifact_id FROM comments t WHERE t.conversation_id = sqlc.arg(conversation_id)));

-- name: SetThreadConversation :exec
UPDATE comments SET conversation_id = ? WHERE id = ?;

-- name: IsThreadConversation :one
-- Whether the conversation works on one of the page's threads.
SELECT EXISTS (SELECT 1 FROM comments WHERE artifact_id = ? AND conversation_id = ? AND parent_id IS NULL);

-- name: AskNotes :exec
-- The page's conversation published version: notes are asked for it, and
-- no longer for the versions before.
INSERT INTO notes (artifact_id, version) VALUES (?, ?);

-- name: SupersedeNotes :exec
UPDATE notes SET done = TRUE WHERE artifact_id = ? AND version < ?;

-- name: ListNotes :many
-- The notes the owner's Shelley is to start or bring.
SELECT n.*, a.owner, a.slug, a.title, a.conversation_id AS page_conversation_id
FROM notes n JOIN artifacts a ON a.id = n.artifact_id
WHERE a.owner = ? AND NOT n.done AND a.conversation_id != ''
ORDER BY n.id;

-- name: GetNotes :one
SELECT n.* FROM notes n JOIN artifacts a ON a.id = n.artifact_id WHERE n.id = ? AND a.owner = ?;

-- name: StartNotes :exec
UPDATE notes SET conversation_id = ? WHERE id = ? AND conversation_id = '';

-- name: FinishNotes :exec
UPDATE notes SET done = TRUE, failed = ? WHERE id = ?;

-- name: LatestNotes :one
SELECT * FROM notes WHERE artifact_id = ? ORDER BY version DESC, id DESC LIMIT 1;

-- name: NotesConversation :one
-- The side conversation of the newest notes asked for up to the version.
SELECT CAST(COALESCE((SELECT conversation_id FROM notes
  WHERE artifact_id = ? AND version <= ? AND conversation_id != '' ORDER BY version DESC LIMIT 1), '') AS TEXT);
