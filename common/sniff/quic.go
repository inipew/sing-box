package sniff

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/tls"
	"encoding/binary"
	"io"
	"os"
	"slices"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/ja3"
	"github.com/sagernet/sing-box/common/sniff/internal/qtls"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"

	"golang.org/x/crypto/hkdf"
)

const (
	// ClientHello messages are normally small. Keep sniffing bounded even though
	// QUIC CRYPTO offsets are attacker-controlled 62-bit integers.
	maxQUICCryptoData           = 65535 // Maximum uint16 TLS record payload length.
	maxQUICCryptoFragments      = 256
	maxQUICCryptoInputFragments = 2 * maxQUICCryptoFragments
	maxQUICCryptoInputBytes     = 2 * maxQUICCryptoData
	maxQUICAckRanges            = 4096
)

func QUICClientHello(ctx context.Context, metadata *adapter.InboundContext, packet []byte) error {
	reader := bytes.NewReader(packet)
	typeByte, err := reader.ReadByte()
	if err != nil {
		return err
	}
	if typeByte&0xc0 != 0xc0 {
		return E.New("bad type byte: not a long header")
	}
	var versionNumber uint32
	err = binary.Read(reader, binary.BigEndian, &versionNumber)
	if err != nil {
		return err
	}
	if versionNumber != qtls.VersionDraft29 && versionNumber != qtls.Version1 && versionNumber != qtls.Version2 {
		return E.New("bad version")
	}
	if len(packet) < 1200 {
		return E.New("packet too small for QUIC Initial")
	}
	packetType := (typeByte & 0x30) >> 4
	switch versionNumber {
	case qtls.Version2:
		if packetType != 1 {
			return E.New("not an Initial packet")
		}
	default:
		if packetType != 0 {
			return E.New("not an Initial packet")
		}
	}

	destConnIDLen, err := reader.ReadByte()
	if err != nil {
		return err
	}

	if destConnIDLen == 0 || destConnIDLen > 20 {
		return E.New("bad destination connection id length")
	}

	destConnID := make([]byte, destConnIDLen)
	_, err = io.ReadFull(reader, destConnID)
	if err != nil {
		return err
	}

	srcConnIDLen, err := reader.ReadByte()
	if err != nil {
		return err
	}
	if srcConnIDLen > 20 {
		return E.New("bad source connection id length")
	}

	_, err = io.CopyN(io.Discard, reader, int64(srcConnIDLen))
	if err != nil {
		return err
	}

	tokenLen, err := qtls.ReadUvarint(reader)
	if err != nil {
		return err
	}
	if tokenLen > uint64(reader.Len()) {
		return E.New("invalid token length")
	}

	_, err = io.CopyN(io.Discard, reader, int64(tokenLen))
	if err != nil {
		return err
	}

	packetLen, err := qtls.ReadUvarint(reader)
	if err != nil {
		return err
	}

	hdrLen := int(reader.Size()) - reader.Len()
	if packetLen > uint64(len(packet)-hdrLen) {
		return E.New("invalid packet length")
	}
	// The header-protection sample starts four bytes after the packet-number
	// offset and must be wholly contained in this QUIC packet. Do not let a
	// truncated/coalesced packet borrow bytes from the following packet.
	if packetLen < 4+aes.BlockSize {
		return E.New("packet too short for header protection sample")
	}
	packetEnd := hdrLen + int(packetLen)
	sampleOffset := hdrLen + 4
	if sampleOffset > packetEnd || aes.BlockSize > packetEnd-sampleOffset {
		return E.New("header protection sample exceeds packet boundary")
	}
	pnBytes := packet[sampleOffset : sampleOffset+aes.BlockSize]

	var salt []byte
	switch versionNumber {
	case qtls.Version1:
		salt = qtls.SaltV1
	case qtls.Version2:
		salt = qtls.SaltV2
	default:
		salt = qtls.SaltOld
	}
	var hkdfHeaderProtectionLabel string
	switch versionNumber {
	case qtls.Version2:
		hkdfHeaderProtectionLabel = qtls.HKDFLabelHeaderProtectionV2
	default:
		hkdfHeaderProtectionLabel = qtls.HKDFLabelHeaderProtectionV1
	}
	initialSecret := hkdf.Extract(crypto.SHA256.New, destConnID, salt)
	secret := qtls.HKDFExpandLabel(crypto.SHA256, initialSecret, []byte{}, "client in", crypto.SHA256.Size())
	hpKey := qtls.HKDFExpandLabel(crypto.SHA256, secret, []byte{}, hkdfHeaderProtectionLabel, 16)
	block, err := aes.NewCipher(hpKey)
	if err != nil {
		return err
	}
	mask := make([]byte, aes.BlockSize)
	block.Encrypt(mask, pnBytes)
	newPacket := make([]byte, len(packet))
	copy(newPacket, packet)
	newPacket[0] ^= mask[0] & 0xf
	for i := range newPacket[hdrLen : hdrLen+4] {
		newPacket[hdrLen+i] ^= mask[i+1]
	}
	packetNumberLength := newPacket[0]&0x3 + 1
	if hdrLen+int(packetNumberLength) > packetEnd {
		return E.New("packet number exceeds packet boundary")
	}
	var packetNumber uint32
	switch packetNumberLength {
	case 1:
		packetNumber = uint32(newPacket[hdrLen])
	case 2:
		packetNumber = uint32(binary.BigEndian.Uint16(newPacket[hdrLen:]))
	case 3:
		packetNumber = uint32(newPacket[hdrLen+2]) | uint32(newPacket[hdrLen+1])<<8 | uint32(newPacket[hdrLen])<<16
	case 4:
		packetNumber = binary.BigEndian.Uint32(newPacket[hdrLen:])
	default:
		return E.New("bad packet number length")
	}
	extHdrLen := hdrLen + int(packetNumberLength)
	copy(newPacket[extHdrLen:hdrLen+4], packet[extHdrLen:])
	data := newPacket[extHdrLen:packetEnd]

	var keyLabel string
	var ivLabel string
	switch versionNumber {
	case qtls.Version2:
		keyLabel = qtls.HKDFLabelKeyV2
		ivLabel = qtls.HKDFLabelIVV2
	default:
		keyLabel = qtls.HKDFLabelKeyV1
		ivLabel = qtls.HKDFLabelIVV1
	}

	key := qtls.HKDFExpandLabel(crypto.SHA256, secret, []byte{}, keyLabel, 16)
	iv := qtls.HKDFExpandLabel(crypto.SHA256, secret, []byte{}, ivLabel, 12)
	cipher := qtls.AEADAESGCMTLS13(key, iv)
	nonce := make([]byte, int32(cipher.NonceSize()))
	binary.BigEndian.PutUint64(nonce[len(nonce)-8:], uint64(packetNumber))
	decrypted, err := cipher.Open(newPacket[extHdrLen:extHdrLen], nonce, data, newPacket[:extHdrLen])
	if err != nil {
		return err
	}
	var frameType byte
	var fragments []qCryptoFragment
	decryptedReader := bytes.NewReader(decrypted)
	const (
		frameTypePadding         = 0x00
		frameTypePing            = 0x01
		frameTypeAck             = 0x02
		frameTypeAck2            = 0x03
		frameTypeCrypto          = 0x06
		frameTypeConnectionClose = 0x1c
	)
	var frameTypeList []uint8
	for {
		frameType, err = decryptedReader.ReadByte()
		if err == io.EOF {
			break
		}
		frameTypeList = append(frameTypeList, frameType)
		switch frameType {
		case frameTypePadding:
			continue
		case frameTypePing:
			continue
		case frameTypeAck, frameTypeAck2:
			if err = skipQUICAckFrame(decryptedReader, frameType == frameTypeAck2); err != nil {
				return err
			}
		case frameTypeCrypto:
			var offset uint64
			offset, err = qtls.ReadUvarint(decryptedReader)
			if err != nil {
				return err
			}
			var length uint64
			length, err = qtls.ReadUvarint(decryptedReader)
			if err != nil {
				return err
			}
			if offset > maxQUICCryptoData || length > maxQUICCryptoData-offset {
				return E.New("CRYPTO frame exceeds sniffing limit")
			}
			if length > uint64(decryptedReader.Len()) {
				return E.New("invalid CRYPTO frame length")
			}
			if len(fragments) >= maxQUICCryptoFragments {
				return E.New("too many CRYPTO fragments")
			}
			index := len(decrypted) - decryptedReader.Len()
			fragments = append(fragments, qCryptoFragment{offset, length, decrypted[index : index+int(length)]})
			_, err = decryptedReader.Seek(int64(length), io.SeekCurrent)
			if err != nil {
				return err
			}
		case frameTypeConnectionClose:
			if err = skipQUICConnectionClose(decryptedReader); err != nil {
				return err
			}
		default:
			return os.ErrInvalid
		}
	}
	if len(fragments) == 0 && metadata.SniffContext == nil {
		return E.New("no CRYPTO frame found")
	}
	cryptoData, pendingFragments, err := collectQUICCrypto(metadata, fragments)
	if err != nil {
		return err
	}
	buffer := buf.NewSize(5 + len(cryptoData))
	defer buffer.Release()
	buffer.WriteByte(0x16)
	binary.Write(buffer, binary.BigEndian, uint16(0x0303))
	binary.Write(buffer, binary.BigEndian, uint16(len(cryptoData)))
	buffer.Write(cryptoData)
	fingerprint, err := ja3.Compute(buffer.Bytes())
	if err != nil {
		metadata.SniffContext = pendingFragments
		return E.Cause1(ErrNeedMoreData, err)
	}
	metadata.Protocol = C.ProtocolQUIC
	if domain := M.ParseSocksaddrHostPort(fingerprint.ServerName, 0).Fqdn; domain != "" && (domain != metadata.ECHPublicName || !slices.Contains(fingerprint.Extensions, extensionEncryptedClientHello)) {
		metadata.Domain = domain
	}
	for metadata.Client == "" {
		if len(frameTypeList) == 1 {
			metadata.Client = C.ClientFirefox
			break
		}
		if len(frameTypeList) > 0 && frameTypeList[0] == frameTypeCrypto && isZero(frameTypeList[1:]) {
			if len(fingerprint.Versions) == 2 && fingerprint.Versions[0]&ja3.GreaseBitmask == 0x0A0A &&
				len(fingerprint.EllipticCurves) == 5 && fingerprint.EllipticCurves[0]&ja3.GreaseBitmask == 0x0A0A {
				metadata.Client = C.ClientSafari
				break
			}
			if len(fingerprint.CipherSuites) == 1 && fingerprint.CipherSuites[0] == tls.TLS_AES_256_GCM_SHA384 &&
				len(fingerprint.EllipticCurves) == 1 && fingerprint.EllipticCurves[0] == uint16(tls.X25519) &&
				len(fingerprint.SignatureAlgorithms) == 1 && fingerprint.SignatureAlgorithms[0] == uint16(tls.ECDSAWithP256AndSHA256) {
				metadata.Client = C.ClientSafari
				break
			}
		}

		if len(frameTypeList) > 0 && frameTypeList[len(frameTypeList)-1] == frameTypeCrypto && isZero(frameTypeList[:len(frameTypeList)-1]) {
			metadata.Client = C.ClientQUICGo
			break
		}

		if count(frameTypeList, frameTypeCrypto) > 1 || count(frameTypeList, frameTypePing) > 0 {
			if isQUICGo(fingerprint) {
				metadata.Client = C.ClientQUICGo
			} else {
				metadata.Client = C.ClientChromium
			}
			break
		}

		metadata.Client = C.ClientUnknown
		//nolint:staticcheck
		break
	}
	return nil
}

func collectQUICCrypto(metadata *adapter.InboundContext, fragments []qCryptoFragment) ([]byte, []qCryptoFragment, error) {
	if metadata.SniffContext != nil {
		previous, ok := metadata.SniffContext.([]qCryptoFragment)
		if !ok {
			return nil, nil, E.New("invalid QUIC sniff context")
		}
		if len(previous)+len(fragments) > maxQUICCryptoInputFragments {
			return nil, nil, E.New("too many accumulated CRYPTO fragments")
		}
		fragments = append(fragments, previous...)
		metadata.SniffContext = nil
	}
	return normalizeQUICCrypto(fragments)
}

func normalizeQUICCrypto(fragments []qCryptoFragment) ([]byte, []qCryptoFragment, error) {
	if len(fragments) > maxQUICCryptoInputFragments {
		return nil, nil, E.New("too many input CRYPTO fragments")
	}
	var inputBytes uint64
	var end uint64
	for _, fragment := range fragments {
		if fragment.offset > maxQUICCryptoData || fragment.length > maxQUICCryptoData-fragment.offset {
			return nil, nil, E.New("CRYPTO fragment exceeds sniffing limit")
		}
		if uint64(len(fragment.payload)) != fragment.length {
			return nil, nil, E.New("invalid CRYPTO fragment payload length")
		}
		inputBytes += fragment.length
		if inputBytes > maxQUICCryptoInputBytes {
			return nil, nil, E.New("accumulated CRYPTO payload exceeds sniffing limit")
		}
		if fragment.length == 0 {
			continue
		}
		end = max(end, fragment.offset+fragment.length)
	}

	// A fixed upper bound avoids sparse attacker-controlled allocations. The
	// bitmap also lets identical retransmissions collapse into one stored copy.
	data := make([]byte, int(end))
	present := make([]bool, int(end))
	for _, fragment := range fragments {
		start := int(fragment.offset)
		for i, value := range fragment.payload {
			index := start + i
			if present[index] {
				if data[index] != value {
					return nil, nil, E.New("conflicting overlapping CRYPTO fragments")
				}
				continue
			}
			data[index] = value
			present[index] = true
		}
	}

	contiguous := 0
	for contiguous < len(present) && present[contiguous] {
		contiguous++
	}

	// Persist only unique, contiguous runs. This bounds retained payload memory
	// by the CRYPTO address space rather than by retransmission count.
	var normalized []qCryptoFragment
	for start := 0; start < len(present); {
		if !present[start] {
			start++
			continue
		}
		end := start + 1
		for end < len(present) && present[end] {
			end++
		}
		payload := bytes.Clone(data[start:end])
		normalized = append(normalized, qCryptoFragment{
			offset:  uint64(start),
			length:  uint64(end - start),
			payload: payload,
		})
		start = end
	}
	if len(normalized) > maxQUICCryptoFragments {
		return nil, nil, E.New("too many normalized CRYPTO fragments")
	}
	return data[:contiguous], normalized, nil
}

func assembleQUICCrypto(fragments []qCryptoFragment) ([]byte, error) {
	data, _, err := normalizeQUICCrypto(fragments)
	return data, err
}

func skipQUICAckFrame(reader *bytes.Reader, ecn bool) error {
	if _, err := qtls.ReadUvarint(reader); err != nil { // Largest Acknowledged
		return err
	}
	if _, err := qtls.ReadUvarint(reader); err != nil { // ACK Delay
		return err
	}
	ackRangeCount, err := qtls.ReadUvarint(reader)
	if err != nil {
		return err
	}
	if ackRangeCount > maxQUICAckRanges || ackRangeCount > uint64(reader.Len()/2) {
		return E.New("invalid ACK range count")
	}
	if _, err = qtls.ReadUvarint(reader); err != nil { // First ACK Range
		return err
	}
	for i := uint64(0); i < ackRangeCount; i++ {
		if _, err = qtls.ReadUvarint(reader); err != nil { // Gap
			return err
		}
		if _, err = qtls.ReadUvarint(reader); err != nil { // ACK Range Length
			return err
		}
	}
	if ecn {
		for i := 0; i < 3; i++ {
			if _, err = qtls.ReadUvarint(reader); err != nil {
				return err
			}
		}
	}
	return nil
}

func skipQUICConnectionClose(reader *bytes.Reader) error {
	if _, err := qtls.ReadUvarint(reader); err != nil { // Error Code
		return err
	}
	if _, err := qtls.ReadUvarint(reader); err != nil { // Triggering Frame Type
		return err
	}
	length, err := qtls.ReadUvarint(reader)
	if err != nil {
		return err
	}
	if length > uint64(reader.Len()) {
		return E.New("invalid CONNECTION_CLOSE reason phrase length")
	}
	_, err = io.CopyN(io.Discard, reader, int64(length))
	return err
}

func isZero(slices []uint8) bool {
	for _, slice := range slices {
		if slice != 0 {
			return false
		}
	}
	return true
}

func count(slices []uint8, value uint8) int {
	var times int
	for _, slice := range slices {
		if slice == value {
			times++
		}
	}
	return times
}

type qCryptoFragment struct {
	offset  uint64
	length  uint64
	payload []byte
}
