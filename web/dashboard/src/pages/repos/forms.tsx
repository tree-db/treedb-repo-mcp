// What the forms of the Repos page share.
import { ADMIN_DISABLED_TIP } from '../../rules/repos-rules';
import type { ReactNode } from 'react';
import { ActButton } from '../../shared/act';

export interface Said { tone: 'ok' | 'warn' | 'danger'; text: string }

export function Feedback({ said, ...rest }: { said: Said | null; id?: string }) {
  return <div {...rest} className={said ? `repos-feedback tone-${said.tone}` : 'repos-feedback'} hidden={!said} role={said?.tone === 'danger' ? 'alert' : 'status'}>{said?.text}</div>;
}

const contentOf = (form: HTMLFormElement) => JSON.stringify([...form.elements].map((field) => [(field as HTMLInputElement).value, (field as HTMLInputElement).checked]));

// It stays there while it is closed, so that a draft is not lost. `unchanged` tells later whether it still has what was sent.
export function SlideForm({ id, about, open, admin, submit, close = 'Cancel', onClose, onSend, children, below }: {
  id: string; about: string; open: boolean; admin: boolean; submit: string; close?: string; onClose: () => void; children: ReactNode; below?: ReactNode;
  onSend: (text: (field: string) => string, form: HTMLFormElement, unchanged: () => boolean) => void;
}) {
  return (
    <form
      id={id} className="compose-panel" hidden={!open}
      onSubmit={(ev) => {
        ev.preventDefault();
        const form = ev.currentTarget;
        const sent = contentOf(form);
        onSend((field) => (form.elements.namedItem(field) as HTMLInputElement).value.trim(), form, () => contentOf(form) === sent);
      }}
    >
      <div className="form-row">
        {children}
        <ActButton about={about} type="submit" look="primary" disabled={!admin} title={admin ? '' : ADMIN_DISABLED_TIP}>{submit}</ActButton>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>{close}</button>
      </div>
      {below}
    </form>
  );
}
