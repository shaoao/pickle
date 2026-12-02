// Package hgsign signs Hongguo (com.phoenix.read) app API requests with the
// x-gorgon, x-helios and x-medusa v5 headers.
//
// It is copied from github.com/margbug01/openhongguo internal/protocol/sign at
// v0.4.2-0.20261130043554-25b18eb2219b (aes, const, f13, f13_v5, gorgon,
// helios, medusa, medusa_device, medusa_v5, prim, proto, request, sm3 and the
// playback v5 constants and AES), because that package is internal to the
// module and account requests need it directly. The algorithms are unchanged;
// fix them upstream first and copy them back here.
package hgsign
