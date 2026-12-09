package sv2

// Job Declaration Protocol message codec, client subset — Full-Template mode
// only (the mode that lets the pool actually validate a declared job, as
// opposed to Coinbase-only mode's blind trust-the-fee-number approach).
// Field layouts from the spec (06-Job-Declaration-Protocol.md +
// 08-Message-Types.md), independent of asicpool's server-side
// implementation of the same spec.

// ---- AllocateMiningJobToken (client -> server) -----------------------------

type AllocateMiningJobToken struct {
	UserIdentifier string
	RequestID      uint32
}

func (m *AllocateMiningJobToken) Encode() ([]byte, error) {
	w := newWriter()
	if err := w.Str0_255(m.UserIdentifier); err != nil {
		return nil, err
	}
	w.U32(m.RequestID)
	return w.Bytes(), nil
}

type AllocateMiningJobTokenSuccess struct {
	RequestID         uint32
	MiningJobToken    []byte // B0_255
	CoinbaseTxOutputs []byte // B0_64K
}

func DecodeAllocateMiningJobTokenSuccess(b []byte) (*AllocateMiningJobTokenSuccess, error) {
	r := newReader(b)
	m := &AllocateMiningJobTokenSuccess{}
	var err error
	if m.RequestID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.MiningJobToken, err = r.B0_255(); err != nil {
		return nil, err
	}
	if m.CoinbaseTxOutputs, err = r.B0_64K(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "AllocateMiningJobTokenSuccess")
}

// ---- DeclareMiningJob (client -> server) -----------------------------------

type DeclareMiningJob struct {
	RequestID        uint32
	MiningJobToken   []byte   // B0_255
	Version          uint32
	CoinbaseTxPrefix []byte   // B0_64K
	CoinbaseTxSuffix []byte   // B0_64K
	WtxidList        [][]byte // SEQ0_64K[U256], block order, excludes the coinbase
	ExcessData       []byte   // B0_64K
}

func (m *DeclareMiningJob) Encode() ([]byte, error) {
	w := newWriter()
	w.U32(m.RequestID)
	if err := w.B0_255(m.MiningJobToken); err != nil {
		return nil, err
	}
	w.U32(m.Version)
	if err := w.B0_64K(m.CoinbaseTxPrefix); err != nil {
		return nil, err
	}
	if err := w.B0_64K(m.CoinbaseTxSuffix); err != nil {
		return nil, err
	}
	if err := w.SeqU256_64K(m.WtxidList); err != nil {
		return nil, err
	}
	if err := w.B0_64K(m.ExcessData); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

type DeclareMiningJobSuccess struct {
	RequestID         uint32
	NewMiningJobToken []byte // B0_255
}

func DecodeDeclareMiningJobSuccess(b []byte) (*DeclareMiningJobSuccess, error) {
	r := newReader(b)
	m := &DeclareMiningJobSuccess{}
	var err error
	if m.RequestID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.NewMiningJobToken, err = r.B0_255(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "DeclareMiningJobSuccess")
}

type DeclareMiningJobError struct {
	RequestID    uint32
	ErrorCode    string
	ErrorDetails []byte // B0_64K
}

func DecodeDeclareMiningJobError(b []byte) (*DeclareMiningJobError, error) {
	r := newReader(b)
	m := &DeclareMiningJobError{}
	var err error
	if m.RequestID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.ErrorCode, err = r.Str0_255(); err != nil {
		return nil, err
	}
	if m.ErrorDetails, err = r.B0_64K(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "DeclareMiningJobError")
}

// ---- ProvideMissingTransactions (server -> client) -------------------------

type ProvideMissingTransactions struct {
	RequestID             uint32
	UnknownTxPositionList []uint16 // SEQ0_64K[U16]
}

func DecodeProvideMissingTransactions(b []byte) (*ProvideMissingTransactions, error) {
	r := newReader(b)
	m := &ProvideMissingTransactions{}
	var err error
	if m.RequestID, err = r.U32(); err != nil {
		return nil, err
	}
	if m.UnknownTxPositionList, err = r.SeqU16(); err != nil {
		return nil, err
	}
	return m, checkDone(r, "ProvideMissingTransactions")
}

// ---- ProvideMissingTransactions.Success (client -> server) ----------------

type ProvideMissingTransactionsSuccess struct {
	RequestID       uint32
	TransactionList [][]byte // SEQ0_64K[B0_16M]
}

func (m *ProvideMissingTransactionsSuccess) Encode() ([]byte, error) {
	w := newWriter()
	w.U32(m.RequestID)
	if err := w.SeqB0_16M(m.TransactionList); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

// ---- PushSolution (client -> server) ---------------------------------------

type PushSolution struct {
	Extranonce []byte // B0_32; the FULL extranonce
	PrevHash   []byte // U256
	Nonce      uint32
	NTime      uint32
	NBits      uint32
	Version    uint32
}

func (m *PushSolution) Encode() ([]byte, error) {
	w := newWriter()
	if err := w.B0_32(m.Extranonce); err != nil {
		return nil, err
	}
	if err := w.U256(m.PrevHash); err != nil {
		return nil, err
	}
	w.U32(m.Nonce)
	w.U32(m.NTime)
	w.U32(m.NBits)
	w.U32(m.Version)
	return w.Bytes(), nil
}
