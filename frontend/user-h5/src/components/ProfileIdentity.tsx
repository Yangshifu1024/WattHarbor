import { useRef, useState } from 'react';
import type { ChargeUserProfile } from '../api/models';
import { session } from '../api/session';

export function ProfileIdentity({
  profile,
  refresh,
  onBindPhone,
}: {
  profile: ChargeUserProfile;
  refresh: () => Promise<void>;
  onBindPhone: () => void;
}) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(profile.nickname);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState('');
  const submitting = useRef(false);

  async function save(value: string) {
    if (submitting.current) return;
    const nickname = value.trim();
    if (!nickname) {
      setNotice('请先填写昵称');
      return;
    }
    submitting.current = true;
    setBusy(true);
    const generation = session.generation;
    try {
      await session.request('POST', '/user/profile/nickname', { nickname });
      if (session.generation === generation) {
        setEditing(false);
        await refresh();
      }
    } catch (error) {
      if (session.generation === generation) {
        setNotice((error as Error).message || '昵称保存失败，请重试');
      }
    } finally {
      submitting.current = false;
      setBusy(false);
    }
  }

  return (
    <div className="identity-copy">
      {editing ? (
        <form
          className="nickname-form"
          onSubmit={(e) => {
            e.preventDefault();
            save(draft);
          }}
        >
          <input
            type="text"
            name="nickname"
            maxLength={64}
            aria-label="微信昵称"
            autoFocus
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Escape' && !busy) {
                setEditing(false);
                setNotice('');
              }
            }}
            placeholder="填写微信昵称"
          />
          {notice && <span className="error">{notice}</span>}
          <div className="nickname-actions">
            <button type="submit" data-variant="primary" disabled={busy}>
              <span>{busy ? '保存中…' : '保存'}</span>
            </button>
            <button
              type="button"
              disabled={busy}
              onClick={() => {
                setEditing(false);
                setNotice('');
              }}
            >
              取消
            </button>
          </div>
        </form>
      ) : (
        <button
          type="button"
          className="identity-name"
          onClick={() => {
            setDraft(profile.nickname);
            setNotice('');
            setEditing(true);
          }}
        >
          {profile.nickname || '填写微信昵称'}
        </button>
      )}
      {profile.phone_bound && profile.phone ? (
        <span className="identity-phone">{profile.phone}</span>
      ) : (
        <button type="button" className="identity-phone" onClick={onBindPhone}>
          {profile.phone_bound ? '查看手机号' : '绑定手机号'}
        </button>
      )}
    </div>
  );
}
