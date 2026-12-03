import {useEffect, useRef, useState} from 'react';
import type {FormEvent} from 'react';
import type {PageProps, ScheduledBooking} from '../types';
import {Dialog} from '../components/Dialog';
import {Button, Contact, FormError, Pill, errorMessage} from '../components/ui';
import {Icon} from '../components/Icon';
import {parseLabels} from '../lib/labels';
import {scheduledTime, scheduledWindow} from '../lib/schedule';
import {ClusterName, timestamp} from './developer-utils';

type Props = Pick<PageProps, 'data' | 'api' | 'refresh' | 'notify'> & {open: boolean; onClose: () => void};

export default function ScheduledBookings({data, api, refresh, notify, open, onClose}: Props) {
  const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
  const [cluster, setCluster] = useState('');
  const [selector, setSelector] = useState('');
  const [start, setStart] = useState('');
  const [end, setEnd] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [cancel, setCancel] = useState<ScheduledBooking | null>(null);
  const [reason, setReason] = useState('');
  const requestKey = useRef<string | null>(null);
  const running = useRef(false);
  const reservations = [...data.scheduledBookings].filter(item => item.state !== 'COMPLETED' && item.state !== 'CANCELLED').sort((a, b) => a.starts_at.localeCompare(b.starts_at) || a.id.localeCompare(b.id));
  useEffect(() => {
    const now = Date.now();
    const next = reservations.flatMap(item => [Date.parse(item.starts_at), Date.parse(item.ends_at)]).filter(at => at > now).sort((a, b) => a - b)[0];
    if (!next) return;
    // Refresh the boundary once; GETs do not extend a booking or assert presence.
    const timer = window.setTimeout(() => {void refresh().catch(() => {});}, Math.min(next - now + 500, 24 * 3600000));
    return () => window.clearTimeout(timer);
  }, [data.scheduledBookings, refresh]);
  function closeSchedule() {if (!busy) {setError(''); onClose();}}
  function changed() {requestKey.current = null; setError('');}
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (running.current) return;
    running.current = true; setBusy(true); setError('');
    try {
      const times = scheduledWindow(start, end);
      const labels = parseLabels(selector);
      const key = requestKey.current || crypto.randomUUID(); requestKey.current = key;
      const item = await api<ScheduledBooking>('/v1/scheduled-bookings', {method: 'POST', body: {cluster, selector: labels, ...times, timezone}, headers: {'Idempotency-Key': key}});
      requestKey.current = null;
      onClose(); setStart(''); setEnd(''); setCluster(''); setSelector('');
      try {await refresh(); notify(`Scheduled ${data.clusters.find(value => value.id === item.cluster)?.name || item.cluster}. Your current primary is unchanged.`);}
      catch {notify('Reservation saved. Refresh the workspace to load its status.', true);}
    } catch (failure) {setError(errorMessage(failure));}
    finally {running.current = false; setBusy(false);}
  }
  async function cancelReservation(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!cancel || running.current) return;
    const why = reason.trim();
    if (data.session.user.admin && !why) {setError('Enter an audit reason for an administrator cancellation.'); return;}
    running.current = true; setBusy(true); setError('');
    try {
      await api(`/v1/scheduled-bookings/${encodeURIComponent(cancel.id)}/cancel`, {method: 'POST', body: {reason: why}});
      setCancel(null); setReason('');
      try {await refresh(); notify('Scheduled reservation cancelled. Workloads and personal tokens remain.');}
      catch {notify('Reservation cancelled. Refresh to load the latest schedule.', true);}
    } catch (failure) {setError(errorMessage(failure));}
    finally {running.current = false; setBusy(false);}
  }
  return <>
    <div className="section-title section-heading"><div><h2>Scheduled bookings</h2><p>One-off reservations for your team. Limits apply to overlapping windows.</p></div><span className="meta-count">{reservations.length} upcoming or active</span></div>
    <section id="scheduled-bookings" className="panel flush table-wrap mobile-records" aria-label="Team scheduled bookings">
      {!reservations.length ? <div className="empty"><strong>No scheduled bookings.</strong><p>Reserve a future window with Schedule booking.</p></div> : <table className="mobile-records"><thead><tr>{['Cluster', 'Developer', 'Reserved window', 'Status', 'Actions'].map(label => <th key={label} scope="col">{label}</th>)}</tr></thead><tbody>{reservations.map(item => <tr key={item.id} data-schedule-id={item.id}>
        <td data-label="Cluster"><ClusterName cluster={data.clusters.find(value => value.id === item.cluster)} fallback={item.cluster}/><small className="mono">{item.id}</small></td>
        <td data-label="Developer"><Contact person={item}/>{item.owner === data.session.owner_id && <small>Your reservation</small>}</td>
        <td data-label="Reserved window"><strong>{scheduledTime(item.starts_at, item.timezone)}</strong><small>until {scheduledTime(item.ends_at, item.timezone)}</small><small>{item.timezone}</small></td>
        <td data-label="Status"><Pill tone={item.state === 'BLOCKED' ? 'warning' : item.state === 'ACTIVE' ? 'brand' : 'neutral'}>{item.state === 'SCHEDULED' ? 'Scheduled' : item.state === 'BLOCKED' ? 'Waiting for readiness' : 'Active'}</Pill><small>{item.reason}</small></td>
        <td data-label="Actions">{item.owner === data.session.owner_id || data.session.user.admin ? <Button className="button danger-text" onClick={() => {setError(''); setReason(''); setCancel(item);}}>Cancel reservation</Button> : <span className="muted">Reserved by teammate</span>}</td>
      </tr>)}</tbody></table>}
    </section>
    <Dialog open={open} busy={busy} onClose={closeSchedule} title="Schedule booking" description="Reserve a whole cluster for a fixed future window." id="schedule-dialog" footer={<><Button onClick={closeSchedule} disabled={busy}>Cancel</Button><button form="schedule-form" className="button primary" type="submit" disabled={busy}>{busy ? 'Saving…' : 'Reserve window'}</button></>}>
      <form id="schedule-form" onSubmit={submit} onChange={changed} noValidate>
        <FormError message={error}/><fieldset className="form-fields" disabled={busy}>
          <label className="field" htmlFor="schedule-cluster">Cluster<select id="schedule-cluster" value={cluster} onChange={event => setCluster(event.target.value)}><option value="">Choose automatically</option>{data.clusters.map(item => <option key={item.id} value={item.id} disabled={item.maintenance}>{item.name}{item.maintenance ? ' · maintenance' : ''}</option>)}</select><small>Currently occupied clusters can be reserved for a later window. The backend checks overlapping reservations.</small></label>
          <label className="field" htmlFor="schedule-selector">Required labels<input id="schedule-selector" value={selector} onChange={event => setSelector(event.target.value)} maxLength={10000} placeholder="region=eu,type=test" autoComplete="off"/><small>Optional key=value pairs. Automatic selection assigns a specific matching cluster when saved.</small></label>
          <div className="two-columns fields"><label className="field" htmlFor="schedule-start">Start<input id="schedule-start" type="datetime-local" value={start} onChange={event => setStart(event.target.value)} required/></label><label className="field" htmlFor="schedule-end">End<input id="schedule-end" type="datetime-local" value={end} onChange={event => setEnd(event.target.value)} required/></label></div>
          <p className="quiet-note" id="schedule-timezone"><Icon name="clock"/>Dates use {timezone}, including daylight saving changes.</p>
          <p className="quiet-note">The window remains reserved while you are inactive. Access ends at its fixed end time, even while commands are active.</p>
        </fieldset>
        <div className="notice warning"><Icon name="info"/><p>Earlier users have a firm handover time. Kubernetes workloads remain for the next developer to handle. Health, maintenance or lifecycle holds can delay access; the reservation still ends at the selected time.</p></div>
        <p className="quiet-note">Your current primary is not switched. When the reservation starts, use Make primary if another primary is still selected.</p>
      </form>
    </Dialog>
    <Dialog open={Boolean(cancel)} busy={busy} onClose={() => {if (!busy) {setCancel(null); setError('');}}} title="Cancel scheduled reservation?" description={cancel ? `Release the reserved window on ${data.clusters.find(value => value.id === cancel.cluster)?.name || cancel.cluster}.` : ''} footer={<><Button onClick={() => setCancel(null)} disabled={busy}>Keep reservation</Button><button form="cancel-schedule-form" className="button danger" type="submit" disabled={busy}>{busy ? 'Cancelling…' : 'Cancel reservation'}</button></>}>
      {cancel && <><p>{timestamp(cancel.starts_at)} — {timestamp(cancel.ends_at)}</p><p>If this reservation is active, its gateway access ends. Kubernetes workloads and personal tokens remain.</p><form id="cancel-schedule-form" onSubmit={cancelReservation}><FormError message={error}/><label className="field" htmlFor="schedule-cancel-reason">Audit reason{data.session.user.admin ? ' (required)' : ' (optional)'}<input id="schedule-cancel-reason" value={reason} onChange={event => setReason(event.target.value)} maxLength={1000} disabled={busy} autoComplete="off"/></label></form></>}
    </Dialog>
  </>;
}
