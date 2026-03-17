// SPDX-License-Identifier: MIT
pragma solidity 0.8.36;

import {AccessControl} from "@openzeppelin/contracts/access/AccessControl.sol";

/// Decides who may hold the test assets and which contract may move them.
/// Holders cannot send tokens to each other directly: every movement between
/// holders goes through the settlement contract.
contract Policy is AccessControl {
    mapping(address => bool) public eligible;
    address public settlement;

    event EligibilityChanged(address indexed account, bool eligible);
    event SettlementSet(address indexed settlement);

    error NotEligible(address account);
    error OnlySettlement(address operator);
    error AlreadySet();
    error ZeroAddress();

    constructor(address admin) {
        if (admin == address(0)) revert ZeroAddress();
        _grantRole(DEFAULT_ADMIN_ROLE, admin);
    }

    function setEligible(address account, bool ok) external onlyRole(DEFAULT_ADMIN_ROLE) {
        if (account == address(0)) revert ZeroAddress();
        eligible[account] = ok;
        emit EligibilityChanged(account, ok);
    }

    /// One shot, so an admin cannot later swap in a contract with other rules.
    function setSettlement(address s) external onlyRole(DEFAULT_ADMIN_ROLE) {
        if (s == address(0)) revert ZeroAddress();
        if (settlement != address(0)) revert AlreadySet();
        settlement = s;
        emit SettlementSet(s);
    }

    /// Called by both tokens on every balance change. Zero means mint or burn.
    function check(address operator, address from, address to) external view {
        if (from != address(0) && !eligible[from]) revert NotEligible(from);
        if (to != address(0) && !eligible[to]) revert NotEligible(to);
        if (from != address(0) && to != address(0) && operator != settlement) revert OnlySettlement(operator);
    }
}
