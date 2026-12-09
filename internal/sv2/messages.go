package sv2

// Mining Protocol message codec, client subset. Field layouts transcribed
// from the SV2 spec (github.com/stratum-mining/sv2-spec,
// 05-Mining-Protocol.md + 08-Message-Types.md), independently of asicpool's
// server-side implementation of the same spec (see frame.go's package doc
// comment for why there's no shared code).

// Mining Protocol SetupConnection flags (bit positions).
const (
	FlagRequiresStandardJobs  = 1 << 0
	FlagRequiresWorkSelection = 1 << 1
	FlagRequiresVersionRolling = 1 << 2
)

// ---- SetupConnection (connection-level) ------------------------------------

type SetupConnection struct {
	Protocol        uint8
	MinVersion      uint16
	MaxVersion      uint16
	Flags           uint32
	EndpointHost    string
	EndpointPort    uint16
	Vendor          string
	HardwareVersion string
	Firmware        string
	DeviceID        string
}

func (m *SetupConnection) Encode() ([]byte, error) {
	w := newWriter()
	w.U8(m.Protocol)
	w.U16(m.MinVersion)
	w.U16(m.MaxVersion)
	w.U32(m.Flags)
	if err := w.Str0_255(m.EndpointHost); err != nil {
		return nil, err
	}
	w.U16(m.EndpointPort)
	if err := w.Str0_255(m.Vendor); err != nil {
		return nil, err
	}
	if err := w.Str0_255(m.HardwareVersion); err != nil {
		return nil, err
	}
	if err := w.Str0_255(m.Firmware); err != nil {
		return nil, err
	}
	if err := w.Str0_255(m.DeviceID); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

type SetupConnectionSuccess struct {
	SelectedVersion uint16
	Flags           uint32
}

// Encode exists for test harnesses that simulate the server/responder side
// (this client never sends its own SetupConnectionSuccess in production).
func (m *SetupConnectionSuccess) Encode() ([]byte, error) {
	w := newWriter()
	w.U16(m.SelectedVersion)
	w.U32(m.Flags)
	return w.Bytes(), nil
}

func DecodeSetupConnectionSuccess(b []byte) (*SetupConnectionSuccess, error) {
	r := newReader(b)
	m := &SetupConnectionSuccess{}
	var err error
	if m.SelectedVersion, err = r.U16(); err != nil {
		return nil, err
	}
	if m.Flags, err = r.U32(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "SetupConnectionSuccess")
}

type SetupConnectionError struct {
	Flags     uint32
	ErrorCode string
}

func DecodeSetupConnectionError(b []byte) (*SetupConnectionError, error) {
	r := newReader(b)
	m := &SetupConnectionError{}
	var err error
	if m.Flags, err = r.U32(); err != nil {
		return nil, err
	}
	if m.ErrorCode, err = r.Str0_255(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "SetupConnectionError")
}

// ---- OpenExtendedMiningChannel (channel-level) -----------------------------

type OpenExtendedMiningChannel struct {
	RequestID         uint32
	UserIdentity      string
	NominalHashRate   float32
	MaxTarget         []byte // U256
	MinExtranonceSize uint16
}

func (m *OpenExtendedMiningChannel) Encode() ([]byte, error) {
	w := newWriter()
	w.U32(m.RequestID)
	if err := w.Str0_255(m.UserIdentity); err != nil {
		return nil, err
	}
	w.F32(m.NominalHashRate)
	if err := w.U256(m.MaxTarget); err != nil {
		return nil, err
	}
	w.U16(m.MinExtranonceSize)
	return w.Bytes(), nil
}

type OpenExtendedMiningChannelSuccess struct {
	RequestID        uint32
	ChannelID        uint32
	Target           []byte // U256
	ExtranonceSize   uint16
	ExtranoncePrefix []byte // B0_32
	GroupChannelID   uint32
}

// Encode exists for test harnesses that simulate the server/responder side.
func (m *OpenExtendedMiningChannelSuccess) Encode() ([]byte, error) {
	w := newWriter()
	w.U32(m.RequestID)
	w.U32(m.ChannelID)
	if err := w.U256(m.Target); err != nil {
		return nil, err
	}
	w.U16(m.ExtranonceSize)
	if err := w.B0_32(m.ExtranoncePrefix); err != nil {
		return nil, err
	}
	w.U32(m.GroupChannelID)
	return w.Bytes(), nil
}

func DecodeOpenExtendedMiningChannelSuccess(b []byte) (*OpenExtendedMiningChannelSuccess, error) {
	r := newReader(b)
	m := &OpenExtendedMiningChannelSuccess{}
	var err error
	if m.RequestID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.ChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.Target, err = r.U256(); err != nil {
		return nil, err
	}
	if m.ExtranonceSize, err = r.U16(); err != nil {
		return nil, err
	}
	if m.ExtranoncePrefix, err = r.B0_32(); err != nil {
		return nil, err
	}
	if m.GroupChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "OpenExtendedMiningChannelSuccess")
}

type OpenMiningChannelError struct {
	RequestID uint32
	ErrorCode string
}

func DecodeOpenMiningChannelError(b []byte) (*OpenMiningChannelError, error) {
	r := newReader(b)
	m := &OpenMiningChannelError{}
	var err error
	if m.RequestID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.ErrorCode, err = r.Str0_255(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "OpenMiningChannelError")
}

// ---- NewExtendedMiningJob (channel-level) ----------------------------------

type NewExtendedMiningJob struct {
	ChannelID             uint32
	JobID                 uint32
	NTimeStart            *uint32 // OPTION[U32]; present = activate immediately
	Version               uint32
	VersionRollingAllowed bool
	MerklePath            [][]byte // SEQ0_255[U256]
	CoinbaseTxPrefix      []byte   // B0_64K
	CoinbaseTxSuffix      []byte   // B0_64K
}

func DecodeNewExtendedMiningJob(b []byte) (*NewExtendedMiningJob, error) {
	r := newReader(b)
	m := &NewExtendedMiningJob{}
	var err error
	if m.ChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.JobID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.NTimeStart, err = r.OptionU32(); err != nil {
		return nil, err
	}
	if m.Version, err = r.U32(); err != nil {
		return nil, err
	}
	if m.VersionRollingAllowed, err = r.Bool(); err != nil {
		return nil, err
	}
	if m.MerklePath, err = r.SeqU256(); err != nil {
		return nil, err
	}
	if m.CoinbaseTxPrefix, err = r.B0_64K(); err != nil {
		return nil, err
	}
	if m.CoinbaseTxSuffix, err = r.B0_64K(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "NewExtendedMiningJob")
}

// ---- SetNewPrevHash (channel-level) ----------------------------------------

type SetNewPrevHash struct {
	ChannelID  uint32
	JobID      uint32
	PrevHash   []byte // U256
	NTimeStart uint32
	NBits      uint32
}

// Encode exists for test harnesses that simulate the server/responder side.
func (m *SetNewPrevHash) Encode() ([]byte, error) {
	w := newWriter()
	w.U32(m.ChannelID)
	w.U32(m.JobID)
	if err := w.U256(m.PrevHash); err != nil {
		return nil, err
	}
	w.U32(m.NTimeStart)
	w.U32(m.NBits)
	return w.Bytes(), nil
}

func DecodeSetNewPrevHash(b []byte) (*SetNewPrevHash, error) {
	r := newReader(b)
	m := &SetNewPrevHash{}
	var err error
	if m.ChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.JobID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.PrevHash, err = r.U256(); err != nil {
		return nil, err
	}
	if m.NTimeStart, err = r.U32(); err != nil {
		return nil, err
	}
	if m.NBits, err = r.U32(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "SetNewPrevHash")
}

// ---- SubmitSharesExtended (channel-level) ----------------------------------

type SubmitSharesExtended struct {
	ChannelID      uint32
	SequenceNumber uint32
	JobID          uint32
	Nonce          uint32
	NTime          uint32
	Version        uint32
	Extranonce     []byte // B0_32
}

func (m *SubmitSharesExtended) Encode() ([]byte, error) {
	w := newWriter()
	w.U32(m.ChannelID)
	w.U32(m.SequenceNumber)
	w.U32(m.JobID)
	w.U32(m.Nonce)
	w.U32(m.NTime)
	w.U32(m.Version)
	if err := w.B0_32(m.Extranonce); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

type SubmitSharesSuccess struct {
	ChannelID               uint32
	LastSequenceNumber      uint32
	NewSubmitsAcceptedCount uint32
	NewSharesSum            uint64
}

// Encode exists for test harnesses that simulate the server/responder side.
func (m *SubmitSharesSuccess) Encode() ([]byte, error) {
	w := newWriter()
	w.U32(m.ChannelID)
	w.U32(m.LastSequenceNumber)
	w.U32(m.NewSubmitsAcceptedCount)
	w.U64(m.NewSharesSum)
	return w.Bytes(), nil
}

func DecodeSubmitSharesSuccess(b []byte) (*SubmitSharesSuccess, error) {
	r := newReader(b)
	m := &SubmitSharesSuccess{}
	var err error
	if m.ChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.LastSequenceNumber, err = r.U32(); err != nil {
		return nil, err
	}
	if m.NewSubmitsAcceptedCount, err = r.U32(); err != nil {
		return nil, err
	}
	if m.NewSharesSum, err = r.U64(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "SubmitSharesSuccess")
}

type SubmitSharesError struct {
	ChannelID      uint32
	SequenceNumber uint32
	ErrorCode      string
}

func DecodeSubmitSharesError(b []byte) (*SubmitSharesError, error) {
	r := newReader(b)
	m := &SubmitSharesError{}
	var err error
	if m.ChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.SequenceNumber, err = r.U32(); err != nil {
		return nil, err
	}
	if m.ErrorCode, err = r.Str0_255(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "SubmitSharesError")
}

// ---- SetTarget (channel-level) ---------------------------------------------

type SetTarget struct {
	ChannelID uint32
	Target    []byte // U256
}

func DecodeSetTarget(b []byte) (*SetTarget, error) {
	r := newReader(b)
	m := &SetTarget{}
	var err error
	if m.ChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.Target, err = r.U256(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "SetTarget")
}

// ---- SetCustomMiningJob (client -> server) ---------------------------------
//
// The redemption step for a job declared via the Job Declaration Protocol
// (jd_messages.go) — sent on this same Mining Protocol connection's channel.
// Field layout per spec 05-Mining-Protocol.md §5.3.18: deliberately NOT the
// same prefix/suffix shape NewExtendedMiningJob uses, since the CLIENT
// builds this coinbase from scratch rather than reformatting a pool-given one.

type SetCustomMiningJob struct {
	ChannelID                uint32
	RequestID                uint32
	MiningJobToken           []byte // B0_255
	Version                  uint32
	PrevHash                 []byte // U256
	NTimeStart               uint32
	NBits                    uint32
	CoinbaseTxVersion        uint32
	CoinbasePrefix           []byte   // B0_255
	CoinbaseTxInputNSequence uint32
	CoinbaseTxOutputs        []byte   // B0_64K; CompactSize-prefixed consensus-serialized outputs
	CoinbaseTxLocktime       uint32
	MerklePath               [][]byte // SEQ0_255[U256]
}

func (m *SetCustomMiningJob) Encode() ([]byte, error) {
	w := newWriter()
	w.U32(m.ChannelID)
	w.U32(m.RequestID)
	if err := w.B0_255(m.MiningJobToken); err != nil {
		return nil, err
	}
	w.U32(m.Version)
	if err := w.U256(m.PrevHash); err != nil {
		return nil, err
	}
	w.U32(m.NTimeStart)
	w.U32(m.NBits)
	w.U32(m.CoinbaseTxVersion)
	if err := w.B0_255(m.CoinbasePrefix); err != nil {
		return nil, err
	}
	w.U32(m.CoinbaseTxInputNSequence)
	if err := w.B0_64K(m.CoinbaseTxOutputs); err != nil {
		return nil, err
	}
	w.U32(m.CoinbaseTxLocktime)
	if err := w.SeqU256(m.MerklePath); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

type SetCustomMiningJobSuccess struct {
	ChannelID uint32
	RequestID uint32
	JobID     uint32
}

func DecodeSetCustomMiningJobSuccess(b []byte) (*SetCustomMiningJobSuccess, error) {
	r := newReader(b)
	m := &SetCustomMiningJobSuccess{}
	var err error
	if m.ChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.RequestID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.JobID, err = r.U32(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "SetCustomMiningJobSuccess")
}

type SetCustomMiningJobError struct {
	ChannelID uint32
	RequestID uint32
	ErrorCode string
}

func DecodeSetCustomMiningJobError(b []byte) (*SetCustomMiningJobError, error) {
	r := newReader(b)
	m := &SetCustomMiningJobError{}
	var err error
	if m.ChannelID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.RequestID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.ErrorCode, err = r.Str0_255(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "SetCustomMiningJobError")
}
