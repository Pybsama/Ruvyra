// Wire types of the Ruvyra client protocol (docs/Architecture.md §5),
// mirroring pkg/protocol. Field names are snake_case as on the wire.
// Unknown fields are ignored; enums are lowercase strings.

export const PROTOCOL_VERSION = 1;

export type TrackType = 'audio' | 'video' | 'data';
export type TrackSource = 'unknown' | 'camera' | 'microphone' | 'screen_share' | 'screen_share_audio';
export type Encryption = 'none' | 'gcm' | 'custom';
export type VideoQuality = 'low' | 'medium' | 'high' | 'off';
export type ParticipantState = 'joining' | 'joined' | 'active' | 'disconnected';
export type ParticipantKind = 'standard' | 'agent' | 'egress' | 'ingress';
export type ConnectionQuality = 'excellent' | 'good' | 'poor' | 'lost';
export type StreamState = 'active' | 'paused';
export type SignalTarget = 'publisher' | 'subscriber';
export type DisconnectReason =
  | 'client_initiated'
  | 'duplicate_identity'
  | 'server_shutdown'
  | 'removed'
  | 'room_deleted'
  | 'state_mismatch'
  | 'join_failure'
  | 'signal_close';
export type LeaveAction = 'disconnect' | 'resume' | 'reconnect';
export type RequestReason = 'ok' | 'not_found' | 'not_allowed' | 'limit_exceeded' | 'invalid';

export interface RoomInfo {
  sid: string;
  name: string;
  metadata: string;
  creation_time: number;
  empty_timeout: number;
  departure_timeout: number;
  max_participants: number;
  num_participants: number;
  num_publishers: number;
  active_recording: boolean;
}

export interface ParticipantPermission {
  can_subscribe: boolean;
  can_publish: boolean;
  can_publish_data: boolean;
  can_publish_sources?: TrackSource[];
  can_update_metadata: boolean;
  hidden: boolean;
  recorder: boolean;
  agent: boolean;
}

export interface ParticipantInfo {
  sid: string;
  identity: string;
  name: string;
  metadata: string;
  attributes?: Record<string, string>;
  state: ParticipantState;
  kind: ParticipantKind;
  joined_at: number;
  is_publisher: boolean;
  permission?: ParticipantPermission;
  tracks: TrackInfo[] | null;
  /** Grows with every snapshot; see isNewerInfo. 0 or absent: unversioned server. */
  version?: number;
}

/**
 * Whether next may replace cur. Snapshots can arrive out of order, so an
 * info older than the one held is dropped (Architecture §5.2).
 */
export function isNewerInfo(cur: ParticipantInfo | undefined, next: ParticipantInfo): boolean {
  if (!cur || !next.version) return true;
  return next.version >= (cur.version ?? 0);
}

export interface SimulcastLayer {
  quality: VideoQuality;
  width: number;
  height: number;
  bitrate: number;
  rid?: string;
}

export interface TrackInfo {
  sid: string;
  type: TrackType;
  source: TrackSource;
  name: string;
  mime_type: string;
  mid: string;
  muted: boolean;
  width: number;
  height: number;
  simulcast: boolean;
  disable_dtx: boolean;
  stereo: boolean;
  encryption: Encryption;
  layers?: SimulcastLayer[];
}

export interface SessionDescription {
  type: 'offer' | 'answer';
  sdp: string;
}

export interface ICECandidate {
  candidate: string;
  sdp_mid?: string;
  sdp_mline_index?: number;
  username_fragment?: string;
}

export interface ICEServer {
  urls: string[];
  username?: string;
  credential?: string;
}

export interface ServerInfo {
  version: string;
  protocol: number;
  node_id: string;
  region?: string;
}

export interface ClientConfiguration {
  force_relay?: boolean;
  disable_dynacast?: boolean;
}

// ---- client -> server ----

export interface TrickleRequest {
  candidate: ICECandidate;
  target: SignalTarget;
  final?: boolean;
}

export interface AddTrackRequest {
  cid: string;
  name: string;
  type: TrackType;
  source: TrackSource;
  width?: number;
  height?: number;
  muted?: boolean;
  disable_dtx?: boolean;
  stereo?: boolean;
  encryption?: Encryption;
  layers?: SimulcastLayer[];
  sid?: string;
}

export interface MuteRequest {
  sid: string;
  muted: boolean;
}

export interface SubscriptionRequest {
  track_sids: string[];
  subscribe: boolean;
}

export interface TrackSettingRequest {
  track_sids: string[];
  disabled?: boolean;
  quality?: VideoQuality;
  width?: number;
  height?: number;
  fps?: number;
}

export interface UpdateMetadataRequest {
  metadata?: string;
  name?: string;
  attributes?: Record<string, string>;
}

export interface UpdateLayersRequest {
  track_sid: string;
  layers: SimulcastLayer[];
}

export interface TrackPermission {
  participant_identity: string;
  all_tracks: boolean;
  track_sids?: string[];
}

export interface SubscriptionPermissionRequest {
  all_participants: boolean;
  track_permissions?: TrackPermission[];
}

export interface LeaveRequest {
  reason: DisconnectReason;
  action?: LeaveAction;
  can_reconnect?: boolean;
}

export interface Ping {
  timestamp: number;
  rtt?: number;
}

export interface ClientMessages {
  offer: SessionDescription;
  answer: SessionDescription;
  trickle: TrickleRequest;
  add_track: AddTrackRequest;
  mute: MuteRequest;
  subscription: SubscriptionRequest;
  track_setting: TrackSettingRequest;
  update_metadata: UpdateMetadataRequest;
  update_layers: UpdateLayersRequest;
  subscription_permission: SubscriptionPermissionRequest;
  leave: LeaveRequest;
  ping: Ping;
}

// ---- server -> client ----

export interface JoinResponse {
  room: RoomInfo;
  participant: ParticipantInfo;
  other_participants: ParticipantInfo[] | null;
  server_info: ServerInfo;
  ice_servers: ICEServer[] | null;
  subscriber_primary: boolean;
  ping_interval: number;
  ping_timeout: number;
  client_configuration?: ClientConfiguration;
}

export interface ParticipantUpdate {
  participants: ParticipantInfo[];
}

export interface TrackPublishedResponse {
  cid: string;
  track: TrackInfo;
}

export interface TrackUnpublishedResponse {
  track_sid: string;
}

export interface SpeakerInfo {
  sid: string;
  level: number;
  active: boolean;
}

export interface SpeakersChanged {
  speakers: SpeakerInfo[];
}

export interface ConnectionQualityInfo {
  participant_sid: string;
  quality: ConnectionQuality;
  score: number;
}

export interface ConnectionQualityUpdate {
  updates: ConnectionQualityInfo[];
}

export interface StreamStateInfo {
  participant_sid: string;
  track_sid: string;
  state: StreamState;
}

export interface StreamStateUpdate {
  stream_states: StreamStateInfo[];
}

export interface SubscribedQuality {
  quality: VideoQuality;
  enabled: boolean;
}

export interface SubscribedQualityUpdate {
  track_sid: string;
  subscribed_qualities: SubscribedQuality[];
}

export interface RoomUpdate {
  room: RoomInfo;
}

export interface SubscriptionResponse {
  track_sid: string;
  error: string;
}

export interface SubscriptionPermissionUpdate {
  participant_sid: string;
  track_sid: string;
  allowed: boolean;
}

export interface RefreshToken {
  token: string;
}

export interface RequestResponse {
  request_id?: string;
  reason: RequestReason;
  message?: string;
}

export interface Pong {
  timestamp: number;
  last_ping_timestamp: number;
}

export interface ServerMessages {
  join: JoinResponse;
  answer: SessionDescription;
  offer: SessionDescription;
  trickle: TrickleRequest;
  update: ParticipantUpdate;
  track_published: TrackPublishedResponse;
  track_unpublished: TrackUnpublishedResponse;
  mute: MuteRequest;
  speakers_changed: SpeakersChanged;
  connection_quality: ConnectionQualityUpdate;
  stream_state_update: StreamStateUpdate;
  subscribed_quality_update: SubscribedQualityUpdate;
  room_update: RoomUpdate;
  subscription_response: SubscriptionResponse;
  subscription_permission_update: SubscriptionPermissionUpdate;
  refresh_token: RefreshToken;
  request_response: RequestResponse;
  leave: LeaveRequest;
  pong: Pong;
}

export type ServerMessageType = keyof ServerMessages;
export type ClientMessageType = keyof ClientMessages;

/** A decoded server message. */
export type ServerMessage = {
  [K in ServerMessageType]: { type: K; payload: ServerMessages[K] };
}[ServerMessageType];

const serverTypes = new Set<string>([
  'join', 'answer', 'offer', 'trickle', 'update', 'track_published', 'track_unpublished', 'mute',
  'speakers_changed', 'connection_quality', 'stream_state_update', 'subscribed_quality_update',
  'room_update', 'subscription_response', 'subscription_permission_update', 'refresh_token',
  'request_response', 'leave', 'pong',
]);

/** Encodes a client message as the JSON text frame `{type, payload}`. */
export function encodeClientMessage<K extends ClientMessageType>(type: K, payload: ClientMessages[K]): string {
  return JSON.stringify({ type, payload });
}

/**
 * Decodes a server text frame. Returns undefined for unknown message types
 * (forward compatibility); throws on malformed JSON.
 */
export function decodeServerMessage(data: string): ServerMessage | undefined {
  const env = JSON.parse(data) as { type?: unknown; payload?: unknown };
  if (typeof env.type !== 'string' || !serverTypes.has(env.type)) return undefined;
  return { type: env.type, payload: (env.payload ?? {}) as never } as ServerMessage;
}

/** Converts a browser ICE candidate to the wire shape. */
export function toWireCandidate(c: RTCIceCandidateInit): ICECandidate {
  const out: ICECandidate = { candidate: c.candidate ?? '' };
  if (c.sdpMid != null) out.sdp_mid = c.sdpMid;
  if (c.sdpMLineIndex != null) out.sdp_mline_index = c.sdpMLineIndex;
  if (c.usernameFragment != null) out.username_fragment = c.usernameFragment;
  return out;
}

/** Converts a wire candidate to RTCIceCandidateInit. */
export function fromWireCandidate(c: ICECandidate): RTCIceCandidateInit {
  return {
    candidate: c.candidate,
    sdpMid: c.sdp_mid ?? null,
    sdpMLineIndex: c.sdp_mline_index ?? null,
    usernameFragment: c.username_fragment ?? null,
  };
}
