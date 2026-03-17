// SPDX-License-Identifier: MIT
pragma solidity 0.8.36;

import {AccessControl} from "@openzeppelin/contracts/access/AccessControl.sol";
import {EIP712} from "@openzeppelin/contracts/utils/cryptography/EIP712.sol";
import {ECDSA} from "@openzeppelin/contracts/utils/cryptography/ECDSA.sol";
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {IERC721} from "@openzeppelin/contracts/token/ERC721/IERC721.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";

/// Swaps one invoice for test cash, both or neither.
///
/// Buyer, seller and an independent approver each sign the same EIP-712 terms.
/// The digest covers the chain id and this contract's address, so a signature
/// is worth nothing anywhere else. An operator submits the signatures but has
/// no say over the terms.
contract Settlement is AccessControl, EIP712 {
    using SafeERC20 for IERC20;

    struct Terms {
        bytes32 settlementId;
        address requester;
        address buyer;
        address seller;
        uint256 invoiceId;
        uint256 cashCents;
        uint64 expiresAt;
    }

    bytes32 public constant OPERATOR = keccak256("OPERATOR");
    bytes32 public constant APPROVER = keccak256("APPROVER");
    bytes32 private constant TERMS_TYPE = keccak256(
        "Terms(bytes32 settlementId,address requester,address buyer,address seller,uint256 invoiceId,uint256 cashCents,uint64 expiresAt)"
    );
    bytes32 private constant CANCEL_TYPE = keccak256("Cancel(bytes32 termsHash)");

    IERC20 public immutable cash;
    IERC721 public immutable invoice;

    mapping(bytes32 settlementId => bool) public settled;
    /// Keyed by terms, not by id: otherwise anyone could name themselves
    /// requester in made-up terms and block somebody else's id.
    mapping(bytes32 termsHash => bool) public cancelled;

    event Settled(
        bytes32 indexed settlementId,
        bytes32 indexed termsHash,
        address buyer,
        address seller,
        uint256 invoiceId,
        uint256 cashCents,
        address approver
    );
    event Cancelled(bytes32 indexed settlementId, bytes32 indexed termsHash, address by);

    error BadTerms();
    error Expired(uint64 expiresAt);
    error AlreadySettled(bytes32 settlementId);
    error AlreadyCancelled(bytes32 settlementId);
    error BuyerConsentMissing();
    error SellerConsentMissing();
    error ApproverNotAllowed(address approver);
    error CancellerNotAllowed(address by);
    error NotInvoiceOwner(address owner);
    error InsufficientCash(uint256 available, uint256 required);

    constructor(address admin, IERC20 cash_, IERC721 invoice_) EIP712("InvoiceSettlement", "1") {
        if (admin == address(0) || address(cash_) == address(0) || address(invoice_) == address(0)) revert BadTerms();
        cash = cash_;
        invoice = invoice_;
        _grantRole(DEFAULT_ADMIN_ROLE, admin);
    }

    function termsHash(Terms calldata t) public view returns (bytes32) {
        return _hashTypedDataV4(
            keccak256(
                abi.encode(
                    TERMS_TYPE, t.settlementId, t.requester, t.buyer, t.seller, t.invoiceId, t.cashCents, t.expiresAt
                )
            )
        );
    }

    function settle(Terms calldata t, bytes calldata buyerSig, bytes calldata sellerSig, bytes calldata approverSig)
        external
        onlyRole(OPERATOR)
    {
        _checkTerms(t);
        bytes32 h = termsHash(t);
        if (settled[t.settlementId]) revert AlreadySettled(t.settlementId);
        if (cancelled[h]) revert AlreadyCancelled(t.settlementId);
        if (block.timestamp >= t.expiresAt) revert Expired(t.expiresAt);
        if (_signer(h, buyerSig) != t.buyer) revert BuyerConsentMissing();
        if (_signer(h, sellerSig) != t.seller) revert SellerConsentMissing();
        // The role is read now, so revoking an approver also voids approvals
        // that have not been executed yet.
        address approver = _signer(h, approverSig);
        if (!hasRole(APPROVER, approver) || approver == t.requester || approver == t.buyer || approver == t.seller) {
            revert ApproverNotAllowed(approver);
        }
        _checkAssets(t);

        settled[t.settlementId] = true; // before any external transfer
        emit Settled(t.settlementId, h, t.buyer, t.seller, t.invoiceId, t.cashCents, approver);
        cash.safeTransferFrom(t.buyer, t.seller, t.cashCents);
        // transferFrom rather than safeTransferFrom: no callback into the buyer.
        invoice.transferFrom(t.seller, t.buyer, t.invoiceId);
    }

    /// Any party to the terms, or an approver, can withdraw them by signature.
    function cancel(Terms calldata t, bytes calldata sig) external onlyRole(OPERATOR) {
        _checkTerms(t);
        bytes32 h = termsHash(t);
        if (settled[t.settlementId]) revert AlreadySettled(t.settlementId);
        if (cancelled[h]) revert AlreadyCancelled(t.settlementId);
        address by = _signer(_hashTypedDataV4(keccak256(abi.encode(CANCEL_TYPE, h))), sig);
        if (by != t.requester && by != t.buyer && by != t.seller && !hasRole(APPROVER, by)) {
            revert CancellerNotAllowed(by);
        }
        cancelled[h] = true;
        emit Cancelled(t.settlementId, h, by);
    }

    function _checkAssets(Terms calldata t) private view {
        address owner = invoice.ownerOf(t.invoiceId);
        if (owner != t.seller) revert NotInvoiceOwner(owner);
        uint256 available = cash.balanceOf(t.buyer);
        if (available < t.cashCents) revert InsufficientCash(available, t.cashCents);
    }

    function _checkTerms(Terms calldata t) private pure {
        if (
            t.settlementId == bytes32(0) || t.requester == address(0) || t.buyer == address(0) || t.seller == address(0)
                || t.buyer == t.seller || t.requester == t.buyer || t.requester == t.seller || t.cashCents == 0
                || t.cashCents > uint64(type(int64).max)
        ) revert BadTerms();
    }

    /// Returns zero for a malformed signature. Every caller compares the result
    /// with a non-zero address or a role that zero is never granted.
    function _signer(bytes32 digest, bytes calldata sig) private pure returns (address) {
        (address a, ECDSA.RecoverError err,) = ECDSA.tryRecoverCalldata(digest, sig);
        return err == ECDSA.RecoverError.NoError ? a : address(0);
    }
}
