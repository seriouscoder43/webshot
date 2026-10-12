# A single-threaded x32 syscall probe. A permitted syscall exits unsuccessfully.
.global _start
.section .text
_start:
    mov $0x40000027, %eax
    syscall
    mov $60, %eax
    mov $1, %edi
    syscall
.section .note.GNU-stack,"",@progbits
