"use strict";

const maxSolution = 1 << 24;

document.addEventListener("submit", (event) => {
  const form = event.target;
  const solution = form.querySelector('input[name="solution"]');
  if (!solution || solution.value !== "") {
    return;
  }
  event.preventDefault();
  solution.value = solveProofOfWork(
    solution.dataset.nonce,
    Number(solution.dataset.bits),
  );
  form.submit();
});

function solveProofOfWork(nonce, bits) {
  for (let answer = 0; answer < maxSolution; answer++) {
    if (countLeadingZeroBits(sha256.array(nonce + answer)) >= bits) {
      return String(answer);
    }
  }
  return "";
}

function countLeadingZeroBits(bytes) {
  let count = 0;
  for (const byte of bytes) {
    if (byte !== 0) {
      return count + Math.clz32(byte) - 24;
    }
    count += 8;
  }
  return count;
}
