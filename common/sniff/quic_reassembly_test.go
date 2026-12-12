package sniff

import (
	"bytes"
	"testing"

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

func TestAssembleQUICCryptoReturnsContiguousPrefixAcrossGap(t *testing.T) {
	fragments := []qCryptoFragment{
		{offset: 0, length: 3, payload: []byte("abc")},
		{offset: 5, length: 3, payload: []byte("fgh")},
	}
	got, err := assembleQUICCrypto(fragments)
	require.NoError(t, err)
	require.True(t, bytes.Equal([]byte("abc"), got))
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

func TestAssembleQUICCryptoRejectsTooManyFragments(t *testing.T) {
	fragments := make([]qCryptoFragment, maxQUICCryptoFragments+1)
	_, err := assembleQUICCrypto(fragments)
	require.ErrorContains(t, err, "too many CRYPTO fragments")
}
