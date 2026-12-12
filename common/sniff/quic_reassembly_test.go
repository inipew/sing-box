package sniff

import (
	"bytes"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/stretchr/testify/require"
)

func TestAssembleQUICCryptoOutOfOrder(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: 4, length: 4, payload: []byte("efgh")},
		{offset: 0, length: 4, payload: []byte("abcd")},
	}
	got, err := assembleQUICCrypto(fragments)
	require.NoError(t, err)
	require.Equal(t, []byte("abcdefgh"), got)
}

func TestAssembleQUICCryptoAcceptsIdenticalRetransmission(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: 0, length: 6, payload: []byte("abcdef")},
		{offset: 0, length: 6, payload: []byte("abcdef")},
		{offset: 3, length: 3, payload: []byte("def")},
	}
	got, err := assembleQUICCrypto(fragments)
	require.NoError(t, err)
	require.Equal(t, []byte("abcdef"), got)
}

func TestNormalizeQUICCryptoCompactsRetransmissions(t *testing.T) {
	fragments := make([]qCryptoFragment, 32)
	for i := range fragments {
		fragments[i] = qCryptoFragment{offset: 0, length: 6, payload: []byte("abcdef")}
	}
	got, normalized, err := normalizeQUICCrypto(fragments)
	require.NoError(t, err)
	require.Equal(t, []byte("abcdef"), got)
	require.Len(t, normalized, 1)
	require.Equal(t, uint64(6), normalized[0].length)
	require.Equal(t, []byte("abcdef"), normalized[0].payload)
}

func TestAssembleQUICCryptoAcceptsConsistentPartialOverlap(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: 0, length: 5, payload: []byte("abcde")},
		{offset: 3, length: 5, payload: []byte("defgh")},
	}
	got, err := assembleQUICCrypto(fragments)
	require.NoError(t, err)
	require.Equal(t, []byte("abcdefgh"), got)
}

func TestAssembleQUICCryptoRejectsConflictingOverlap(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: 0, length: 5, payload: []byte("abcde")},
		{offset: 3, length: 5, payload: []byte("dXfgh")},
	}
	_, err := assembleQUICCrypto(fragments)
	require.ErrorContains(t, err, "conflicting overlapping")
}

func TestNormalizeQUICCryptoRetainsSparseRuns(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: 0, length: 3, payload: []byte("abc")},
		{offset: 5, length: 3, payload: []byte("fgh")},
	}
	got, normalized, err := normalizeQUICCrypto(fragments)
	require.NoError(t, err)
	require.Equal(t, []byte("abc"), got)
	require.Len(t, normalized, 2)
	require.Equal(t, uint64(5), normalized[1].offset)
}

func TestCollectQUICCryptoAcrossCalls(t *testing.T) {
	metadata := new(adapter.InboundContext)
	first, pending, err := collectQUICCrypto(metadata, []qCryptoFragment{
		{offset: 4, length: 4, payload: []byte("efgh")},
	})
	require.NoError(t, err)
	require.Empty(t, first)
	require.Len(t, pending, 1)
	metadata.SniffContext = pending

	second, pending, err := collectQUICCrypto(metadata, []qCryptoFragment{
		{offset: 0, length: 4, payload: []byte("abcd")},
	})
	require.NoError(t, err)
	require.Equal(t, []byte("abcdefgh"), second)
	require.Len(t, pending, 1)
	require.Equal(t, uint64(0), pending[0].offset)
	require.Equal(t, uint64(8), pending[0].length)
	require.Nil(t, metadata.SniffContext)
}

func TestNormalizeQUICCryptoBoundsAccumulatedInputBytes(t *testing.T) {
	payload := bytes.Repeat([]byte{'x'}, 50*1024)
	fragments := []qCryptoFragment{
		{offset: 0, length: uint64(len(payload)), payload: payload},
		{offset: 0, length: uint64(len(payload)), payload: payload},
		{offset: 0, length: uint64(len(payload)), payload: payload},
	}
	_, _, err := normalizeQUICCrypto(fragments)
	require.ErrorContains(t, err, "accumulated CRYPTO payload")
}

func TestNormalizeQUICCryptoIgnoresEmptyFragmentPayload(t *testing.T) {
	data, fragments, err := normalizeQUICCrypto([]qCryptoFragment{
		{offset: maxQUICCryptoData, length: 0, payload: nil},
	})
	require.NoError(t, err)
	require.Empty(t, data)
	require.Empty(t, fragments)
}

func TestAssembleQUICCryptoRejectsUnboundedOffset(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: maxQUICCryptoData + 1, length: 1, payload: []byte("x")},
	}
	_, err := assembleQUICCrypto(fragments)
	require.ErrorContains(t, err, "sniffing limit")
}

func TestAssembleQUICCryptoRejectsOffsetLengthOverflow(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: ^uint64(0) - 1, length: 4, payload: []byte("data")},
	}
	_, err := assembleQUICCrypto(fragments)
	require.ErrorContains(t, err, "sniffing limit")
}

func TestAssembleQUICCryptoRejectsPayloadLengthMismatch(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: 0, length: 4, payload: []byte("abc")},
	}
	_, err := assembleQUICCrypto(fragments)
	require.ErrorContains(t, err, "payload length")
}

func TestAssembleQUICCryptoRejectsTooManyInputFragments(t *testing.T) {
	fragments := make([]qCryptoFragment, maxQUICCryptoInputFragments+1)
	_, err := assembleQUICCrypto(fragments)
	require.ErrorContains(t, err, "too many input CRYPTO fragments")
}

func TestAssembleQUICCryptoRejectsTooManyNormalizedFragments(t *testing.T) {
	fragments := make([]qCryptoFragment, maxQUICCryptoFragments+1)
	for i := range fragments {
		fragments[i] = qCryptoFragment{
			offset:  uint64(i * 2),
			length:  1,
			payload: []byte{'x'},
		}
	}
	_, err := assembleQUICCrypto(fragments)
	require.ErrorContains(t, err, "too many normalized CRYPTO fragments")
}

func TestSkipQUICAckFrame(t *testing.T) {
	require.NoError(t, skipQUICAckFrame(bytes.NewReader([]byte{0, 0, 1, 0, 0, 0}), false))
	require.NoError(t, skipQUICAckFrame(bytes.NewReader([]byte{0, 0, 0, 0, 0, 0, 0}), true))
}

func TestSkipQUICAckFrameRejectsRangeCountBeyondPacket(t *testing.T) {
	err := skipQUICAckFrame(bytes.NewReader([]byte{0, 0, 63, 0}), false)
	require.ErrorContains(t, err, "ACK range count")
}

func TestSkipQUICAckFrameAcceptsLargeBoundedRangeCount(t *testing.T) {
	payload := make([]byte, 4+1+2*4097)
	payload[2] = 0x50
	payload[3] = 0x01 // 4097 in a two-byte QUIC varint
	require.NoError(t, skipQUICAckFrame(bytes.NewReader(payload), false))
}

func TestSkipQUICAckFrameRejectsHugeRangeCount(t *testing.T) {
	payload := []byte{0, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	err := skipQUICAckFrame(bytes.NewReader(payload), false)
	require.ErrorContains(t, err, "ACK range count")
}

func TestSkipQUICAckFrameRejectsTruncatedRange(t *testing.T) {
	err := skipQUICAckFrame(bytes.NewReader([]byte{0, 0, 1, 0, 0}), false)
	require.Error(t, err)
}

func TestSkipQUICConnectionCloseValidatesReasonLength(t *testing.T) {
	err := skipQUICConnectionClose(bytes.NewReader([]byte{0, 0, 3, 'o', 'k'}))
	require.ErrorContains(t, err, "reason phrase length")
}

func TestSkipQUICConnectionClose(t *testing.T) {
	require.NoError(t, skipQUICConnectionClose(bytes.NewReader([]byte{0, 0, 2, 'o', 'k'})))
}

func TestCollectQUICCryptoRejectsConflictingOverlapAcrossCalls(t *testing.T) {
	metadata := new(adapter.InboundContext)
	metadata.SniffContext = []qCryptoFragment{
		{offset: 0, length: 4, payload: []byte("abcd")},
	}
	_, _, err := collectQUICCrypto(metadata, []qCryptoFragment{
		{offset: 2, length: 2, payload: []byte("XY")},
	})
	require.ErrorContains(t, err, "conflicting overlapping")
	require.Nil(t, metadata.SniffContext)
}

func TestCollectQUICCryptoDeduplicatesRetransmissionAtFragmentLimit(t *testing.T) {
	metadata := new(adapter.InboundContext)
	previous := make([]qCryptoFragment, maxQUICCryptoFragments)
	for i := range previous {
		previous[i] = qCryptoFragment{
			offset:  uint64(i * 2),
			length:  1,
			payload: []byte{'x'},
		}
	}
	metadata.SniffContext = previous
	_, pending, err := collectQUICCrypto(metadata, []qCryptoFragment{
		{offset: 0, length: 1, payload: []byte{'x'}},
	})
	require.NoError(t, err)
	require.Len(t, pending, maxQUICCryptoFragments)
}
