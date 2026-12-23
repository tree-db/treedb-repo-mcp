// The forms that register a host and claim a lease.
import { type FormEvent, type ReactNode, useRef, useState } from 'react';
import { useFrame } from '../../shared/page';
import { useActs, useHere } from '../../shared/act';

type Values = (name: string) => string;
interface Props { onClose: () => void }

function ActForm({ submit, path, read, done, failed, needs, onClose, children }: Props & {
  submit: string; path: string; needs: string; failed: string; children: ReactNode;
  read: (text: Values, form: FormData) => object;
  done: (needed: string) => string;
}) {
  const { api, ui } = useFrame();
  const { here, again } = useActs();
  const open = useHere(); // somebody can close the form while it is sent, and open a new one
  const running = useRef(false);
  const [busy, setBusy] = useState(false);
  const send = async (ev: FormEvent<HTMLFormElement>) => {
    ev.preventDefault();
    if (running.current) return;
    const form = new FormData(ev.currentTarget);
    const text: Values = (name) => String(form.get(name) ?? '').trim();
    if (!text(needs)) return ui.emitToast(`${needs} is required`, 'danger');
    running.current = true;
    setBusy(true);
    try {
      await api.post(path, read(text, form));
    } catch (err) {
      if (here.current) ui.emitToast((err as Error)?.message || failed, 'danger');
      return;
    } finally {
      running.current = false;
      setBusy(false);
    }
    if (!here.current) return;
    ui.emitToast(done(text(needs)), 'ok');
    if (open.current) onClose();
    await again();
  };
  return (
    <form className="compose-panel compute-form" onSubmit={(ev) => void send(ev)}>
      {children}
      <div className="form-row compute-form-actions">
        <button type="submit" className="btn btn-primary btn-sm" aria-disabled={busy || undefined}>{submit}</button>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>Cancel</button>
      </div>
    </form>
  );
}

const Text = ({ name, hint, value, required }: { name: string; hint: string; value?: string; required?: boolean }) => <input type="text" name={name} placeholder={hint} defaultValue={value} required={required} />;
const Count = ({ name, hint, value, min, step }: { name: string; hint: string; value: string; min: string; step?: string }) => <input type="number" name={name} placeholder={hint} defaultValue={value} min={min} step={step} />;

export function RegisterHost(props: Props) {
  return (
    <ActForm
      {...props} submit="Register Host" path="/api/compute/hosts" needs="host_id" failed="Failed to register host" done={(id) => `Registered compute host ${id}`}
      read={(text, form) => ({
        host_id: text('host_id'),
        ssh_target: text('ssh_target'),
        kind: text('kind') || 'lan',
        os: text('os'),
        arch: text('arch'),
        cores: Number(text('cores')) || 0,
        mem_total_gb: Number(text('mem_total_gb')) || 0,
        max_slots: Number(text('max_slots')) || 1,
        tags: text('tags').split(',').map((tag) => tag.trim()).filter(Boolean),
        allow_exclusive: form.has('allow_exclusive'),
        notes: text('notes'),
      })}
    >
      <div className="form-row">
        <Text name="host_id" hint="host_id (e.g. host185)" required />
        <Text name="ssh_target" hint="ssh_target (e.g. user@192.168.0.185 or local)" />
        <select name="kind"><option value="lan">lan</option><option value="local">local</option><option value="cloud">cloud</option></select>
      </div>
      <div className="form-row">
        <Text name="os" hint="os (linux)" value="linux" />
        <Text name="arch" hint="arch (amd64)" value="amd64" />
        <Count name="cores" hint="cores" min="1" value="8" />
        <Count name="mem_total_gb" hint="RAM GiB" min="1" step="0.5" value="32" />
        <Count name="max_slots" hint="max_slots" min="1" value="2" />
      </div>
      <div className="form-row">
        <Text name="tags" hint="tags (comma-separated, e.g. bench,nvme)" />
        <Text name="notes" hint="notes (optional)" />
        <label className="compute-check-label"><input type="checkbox" name="allow_exclusive" defaultChecked />Allow exclusive</label>
      </div>
    </ActForm>
  );
}

export function ClaimLease({ repo, ...props }: Props & { repo: string }) {
  return (
    <ActForm
      {...props} submit="Claim Lease" path="/api/leases/acquire" needs="resource" failed="Failed to claim lease" done={(resource) => `Claimed lease on ${resource}`}
      read={(text) => ({
        resource: text('resource'),
        repo: text('repo'),
        agent_id: text('agent_id') || 'owner',
        branch: text('branch'),
        task_ref: text('task_ref'),
        summary: text('summary'),
        ttl_sec: Number(text('ttl_sec')) || 300,
      })}
    >
      <div className="form-row">
        <Text name="resource" hint="resource (e.g. issue:470 or file:path)" required />
        <Text name="repo" hint="repo (owner/name)" value={repo} />
        <Text name="agent_id" hint="agent_id" value="owner" />
      </div>
      <div className="form-row">
        <Text name="branch" hint="branch (optional)" />
        <Text name="task_ref" hint="task_ref (optional)" />
        <Count name="ttl_sec" hint="ttl_sec" min="30" value="300" />
        <Text name="summary" hint="summary (optional)" />
      </div>
    </ActForm>
  );
}
